package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/storage/logengine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type isolatedSQLPoolConfig struct {
	executable   string
	args         []string
	env          []string
	logger       *slog.Logger
	workers      int
	queueSize    int
	queueTimeout time.Duration
	queryTimeout time.Duration
}

// isolatedSQLPool keeps a fixed number of pre-warmed child processes that own
// the DuckDB engine. Queries reuse those warm processes instead of paying
// per-request process startup + DuckDB initialization on every SQL call. The
// queue is bounded and fast-fails with ResourceExhausted once saturated.
type isolatedSQLPool struct {
	cfg        isolatedSQLPoolConfig
	workers    []*isolatedSQLWorker
	slots      chan *isolatedSQLWorker
	pending    atomic.Int64
	maxPending int64
	closed     atomic.Bool
	closeOnce  sync.Once
}

type isolatedSQLWorker struct {
	pool *isolatedSQLPool
	id   int
	mu   sync.Mutex

	cmd     *exec.Cmd
	stdin   io.WriteCloser
	reader  *bufio.Reader
	exited  chan struct{}
	closing bool
}

func newIsolatedSQLPool(ctx context.Context, cfg isolatedSQLPoolConfig) (*isolatedSQLPool, error) {
	if cfg.workers < 1 {
		cfg.workers = 1
	}
	if cfg.queueSize < 0 {
		cfg.queueSize = 0
	}
	p := &isolatedSQLPool{
		cfg:        cfg,
		slots:      make(chan *isolatedSQLWorker, cfg.workers),
		maxPending: int64(cfg.workers + cfg.queueSize),
	}
	errCh := make(chan error, cfg.workers)
	for i := 0; i < cfg.workers; i++ {
		w := &isolatedSQLWorker{pool: p, id: i}
		p.workers = append(p.workers, w)
		go func(w *isolatedSQLWorker) {
			errCh <- w.ensureReady(ctx)
		}(w)
	}
	var firstErr error
	for range p.workers {
		if err := <-errCh; err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		p.Close()
		return nil, firstErr
	}
	for _, w := range p.workers {
		p.slots <- w
	}
	return p, nil
}

func (p *isolatedSQLPool) Close() {
	if p == nil {
		return
	}
	p.closed.Store(true)
	p.closeOnce.Do(func() {
		for _, w := range p.workers {
			w.close()
		}
	})
}

func (p *isolatedSQLPool) Pending() int64 {
	if p == nil {
		return 0
	}
	return p.pending.Load()
}

func (p *isolatedSQLPool) Query(ctx context.Context, req isolatedSQLRequest) (*pb.QueryDuckDBSQLResponse, error) {
	if p == nil || p.closed.Load() {
		return nil, status.Error(codes.Unavailable, "isolated SQL worker pool is closed")
	}
	if n := p.pending.Add(1); n > p.maxPending {
		p.pending.Add(-1)
		return nil, status.Errorf(codes.ResourceExhausted, "isolated SQL queue full (%d busy/queued)", n-1)
	}
	defer p.pending.Add(-1)

	var timer *time.Timer
	var timerC <-chan time.Time
	if p.cfg.queueTimeout > 0 {
		timer = time.NewTimer(p.cfg.queueTimeout)
		defer timer.Stop()
		timerC = timer.C
	}
	var worker *isolatedSQLWorker
	select {
	case worker = <-p.slots:
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	case <-timerC:
		return nil, status.Errorf(codes.ResourceExhausted, "isolated SQL queue timed out after %s", p.cfg.queueTimeout)
	}
	if worker == nil {
		return nil, status.Error(codes.Unavailable, "isolated SQL worker unavailable")
	}
	defer func() {
		if p.closed.Load() {
			worker.close()
			return
		}
		p.slots <- worker
	}()

	resp, err := worker.execute(ctx, req, p.cfg.queryTimeout)
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, isolatedSQLErrorStatus(resp.Error)
	}
	return &pb.QueryDuckDBSQLResponse{ResultsJson: resp.ResultsJSON}, nil
}

func isolatedSQLErrorStatus(message string) error {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "context deadline exceeded") || strings.Contains(lower, "timeout"):
		return status.Error(codes.DeadlineExceeded, message)
	case strings.Contains(lower, "resource exhausted") || strings.Contains(lower, "queue full") ||
		strings.Contains(lower, "out of memory") || strings.Contains(lower, "memory limit"):
		return status.Error(codes.ResourceExhausted, message)
	case strings.Contains(lower, "canceled") || strings.Contains(lower, "cancelled"):
		return status.Error(codes.Canceled, message)
	default:
		return status.Error(codes.Internal, message)
	}
}

func (w *isolatedSQLWorker) execute(ctx context.Context, req isolatedSQLRequest, timeout time.Duration) (isolatedSQLResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	queryCtx := ctx
	cancel := func() {}
	if timeout > 0 {
		queryCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	if err := w.ensureReadyLocked(queryCtx); err != nil {
		return isolatedSQLResponse{}, status.Errorf(codes.Unavailable, "isolated SQL worker unavailable: %v", err)
	}
	if deadline, ok := queryCtx.Deadline(); ok {
		remaining := time.Until(deadline).Milliseconds()
		if remaining <= 0 {
			return isolatedSQLResponse{}, status.Errorf(codes.DeadlineExceeded, "isolated SQL query exceeded %s", timeout)
		}
		req.TimeoutMS = remaining
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return isolatedSQLResponse{}, status.Errorf(codes.Internal, "marshal isolated SQL request: %v", err)
	}
	payload = append(payload, '\n')
	if _, err := w.stdin.Write(payload); err != nil {
		w.stopLocked()
		return isolatedSQLResponse{}, status.Errorf(codes.Unavailable, "isolated SQL worker write failed: %v", err)
	}
	line, err := readWorkerLine(queryCtx, w.exited, w.reader)
	if err != nil {
		w.stopLocked()
		if errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
			return isolatedSQLResponse{}, status.Errorf(codes.DeadlineExceeded, "isolated SQL query exceeded %s", timeout)
		}
		if ctx.Err() != nil {
			return isolatedSQLResponse{}, status.FromContextError(ctx.Err()).Err()
		}
		return isolatedSQLResponse{}, status.Errorf(codes.Unavailable, "isolated SQL worker failed: %v", err)
	}
	var resp isolatedSQLResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		w.stopLocked()
		return isolatedSQLResponse{}, status.Errorf(codes.Internal, "decode isolated SQL response: %v", err)
	}
	return resp, nil
}

func (w *isolatedSQLWorker) ensureReady(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ensureReadyLocked(ctx)
}

func (w *isolatedSQLWorker) ensureReadyLocked(ctx context.Context) error {
	if w.cmd != nil && !w.hasExitedLocked() {
		return nil
	}
	if w.cmd != nil {
		w.stopLocked()
	}
	if w.closing {
		return errors.New("isolated SQL worker is closed")
	}
	args := append(append([]string(nil), w.pool.cfg.args...), "--sql-worker")
	cmd := exec.Command(w.pool.cfg.executable, args...)
	cmd.Env = mergeEnv(os.Environ(), w.pool.cfg.env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	reader := bufio.NewReaderSize(stdout, 1<<20)
	readyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	line, err := readWorkerLine(readyCtx, exited, reader)
	if err != nil {
		_ = cmd.Process.Kill()
		<-exited
		return fmt.Errorf("ready handshake: %w", err)
	}
	var ready isolatedSQLResponse
	if err := json.Unmarshal(line, &ready); err != nil || !ready.Ready {
		_ = cmd.Process.Kill()
		<-exited
		if err != nil {
			return fmt.Errorf("ready handshake decode: %w", err)
		}
		return errors.New("isolated SQL worker did not report ready")
	}
	w.cmd = cmd
	w.stdin = stdin
	w.reader = reader
	w.exited = exited
	return nil
}

func (w *isolatedSQLWorker) hasExitedLocked() bool {
	if w.exited == nil {
		return true
	}
	select {
	case <-w.exited:
		return true
	default:
		return false
	}
}

func (w *isolatedSQLWorker) stopLocked() {
	if w.cmd == nil {
		if w.stdin != nil {
			_ = w.stdin.Close()
		}
		w.stdin = nil
		w.reader = nil
		w.exited = nil
		return
	}
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	if w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
	if w.exited != nil {
		select {
		case <-w.exited:
		case <-time.After(2 * time.Second):
		}
	}
	w.cmd = nil
	w.stdin = nil
	w.reader = nil
	w.exited = nil
}

func (w *isolatedSQLWorker) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closing = true
	w.stopLocked()
}

func readWorkerLine(ctx context.Context, exited <-chan struct{}, reader *bufio.Reader) ([]byte, error) {
	type result struct {
		line []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := reader.ReadBytes('\n')
		ch <- result{line: line, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		return r.line, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-exited:
		return nil, errors.New("isolated SQL worker exited")
	}
}

// runIsolatedSQLWorker is the persistent child-loop side of the pool. It
// initializes DuckDB once (the caller has already done so before entering this
// function), emits a ready handshake, then serves one JSON request per line
// until stdin closes or the process is killed.
func runIsolatedSQLWorker(ctx context.Context, engine *logengine.LogEngine) error {
	encoder := json.NewEncoder(os.Stdout)
	if err := encoder.Encode(isolatedSQLResponse{Ready: true}); err != nil {
		return err
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var request isolatedSQLRequest
		if err := json.Unmarshal(line, &request); err != nil {
			if err := encoder.Encode(isolatedSQLResponse{Error: "decode SQL request: " + err.Error()}); err != nil {
				return err
			}
			continue
		}
		queryCtx := ctx
		cancel := func() {}
		if request.TimeoutMS > 0 {
			queryCtx, cancel = context.WithTimeout(ctx, time.Duration(request.TimeoutMS)*time.Millisecond)
		}
		response := executeIsolatedSQLRequest(queryCtx, engine, request)
		cancel()
		if err := encoder.Encode(response); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return nil
}

func executeIsolatedSQLRequest(ctx context.Context, engine *logengine.LogEngine, request isolatedSQLRequest) isolatedSQLResponse {
	from, to := queryRange(request.FromUnixNano, request.ToUnixNano)
	scope := logengine.QueryScope{}
	if request.VisiblePartitionsSet {
		scope = logengine.QueryScope{
			Partitions: append([]string(nil), request.VisiblePartitions...),
			Restricted: true,
		}
	}
	result, err := engine.QueryDuckDBSQL(ctx, request.Dataset, request.Query, from, to, int(request.Limit), scope)
	if err != nil {
		return isolatedSQLResponse{Error: err.Error()}
	}
	data, err := json.Marshal(result)
	if err != nil {
		return isolatedSQLResponse{Error: "marshal result: " + err.Error()}
	}
	return isolatedSQLResponse{ResultsJSON: string(data)}
}
