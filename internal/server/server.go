// Package server implements the MonoFS gRPC server with NutsDB storage.
package server

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/fetcher"
	"github.com/radryc/monofs/internal/metastore"
	"github.com/radryc/monofs/internal/sharding"
	"github.com/radryc/monofs/internal/storage/workspacestore"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/monofs/internal/workspaceledger"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
)

// Server implements the MonoFS gRPC server with NutsDB storage.
type Server struct {
	pb.UnimplementedMonoFSServer

	nodeID       string
	address      string
	dbPath       string // Path to the NutsDB data directory
	gitCachePath string // Path to the git repository cache directory (unused, kept for disk stats)
	startTime    time.Time
	logger       *slog.Logger

	// NutsDB for metadata storage
	db *metastore.Store

	// Blob fetcher for external content retrieval (required)
	blobFetcher BlobFetcher
	kvsStore    KVSStore
	cfgStore    CfgBackendStore

	// Predictor for access pattern learning and prefetching
	predictor *Predictor

	// AccessControl enforces the repo-managed access policy on read RPCs
	// (nil when disabled).
	access *AccessControl

	// internalToken gates the node-local SQL RPCs (QueryDuckDBSQL and
	// QueryPartial). Empty means SQL RPCs are disabled.
	internalToken string

	// Cache for intermediate directories (path -> exists)
	intermediateDirCache sync.Map

	// Negative cache and request coalescing for blobs that cannot be fetched.
	// Repeated reads of a missing blob must not turn into repeated S3 scans.
	blobNegMu  sync.Mutex
	blobNeg    map[string]time.Time
	blobFlight singleflight.Group

	// Stats
	filesServed    atomic.Uint64
	totalFiles     atomic.Int64 // Total files owned by this node
	ownedBytes     atomic.Int64 // Logical bytes owned by this node
	prefetchHits   atomic.Uint64
	prefetchMisses atomic.Uint64

	// Smart proxy / forwarding fields for HRW-based request routing
	enableForwarding bool                        // Enable server-side request forwarding
	routerAddr       string                      // Router service address (host:port)
	routerConn       *grpc.ClientConn            // Router gRPC connection
	routerClient     pb.MonoFSRouterClient       // Router gRPC client
	hrw              *sharding.HRW               // HRW hasher for routing decisions
	peerConns        map[string]*grpc.ClientConn // Connections to peer nodes (nodeID -> conn)
	peerClients      map[string]pb.MonoFSClient  // gRPC clients to peers (nodeID -> client)
	clusterVersion   atomic.Int64                // Current cluster topology version
	refreshInterval  time.Duration               // Topology refresh interval
	stopRefresh      chan struct{}               // Stop topology refresh goroutine
	rpcTimeout       time.Duration               // Timeout for forwarded RPCs
	hrwMu            sync.RWMutex                // Protects hrw and peer clients

	// Doctor telemetry backend
	logEngine DoctorBackend

	// Optional DuckDB query sidecar. When configured, read queries are routed
	// to it and ingest/stats remain on the local logengine.
	logQuerySidecar            pb.MonoFSClient
	logQuerySidecarFallback    bool
	logQuerySidecarProxyTraces bool

	// Phase 1B/6: node-owned ledger (WAL-backed when initialization succeeds).
	workspaceStore *workspacestore.Store
	ledger         *workspaceledger.Ledger

	// transport carries the resolved STRATA_TLS_* contract for outgoing
	// connections. The zero value is plaintext.
	transport transport.Config
}

type repoInfo struct {
	StorageID      string `json:"storage_id"`   // SHA-256 hash (primary key)
	DisplayPath    string `json:"display_path"` // User-visible path
	RepoURL        string `json:"repo_url"`
	Branch         string `json:"branch"`
	CommitHash     string `json:"commit_hash,omitempty"`
	CommitTime     int64  `json:"commit_time,omitempty"`
	CommitMessage  string `json:"commit_message,omitempty"`
	FetchType      string `json:"fetch_type,omitempty"`
	StorageBackend string `json:"storage_backend,omitempty"`
	GuardianURL    string `json:"guardian_url,omitempty"`
}

type storedMetadata struct {
	Path        string `json:"path"`         // Full path: "github.com/owner/repo/path/to/file"
	RepoID      string `json:"repo_id"`      // DEPRECATED: kept for backwards compat
	StorageID   string `json:"storage_id"`   // SHA-256 hash of display path
	DisplayPath string `json:"display_path"` // User-visible repo path
	FilePath    string `json:"file_path"`    // Path within repo: "path/to/file"
	Size        uint64 `json:"size"`
	Mode        uint32 `json:"mode"`
	Mtime       int64  `json:"mtime"`
	BlobHash    string `json:"blob_hash"`
	Branch      string `json:"branch"`
	RepoURL     string `json:"repo_url"`
	IsDir       bool   `json:"is_dir"`
}

type dirMetadata struct {
	Path     string `json:"path"`
	Mode     uint32 `json:"mode"`
	Mtime    int64  `json:"mtime"`
	Explicit bool   `json:"explicit"`
}

// dirIndexEntry represents a file entry in the directory index.
type dirIndexEntry struct {
	Name    string `json:"name"`     // Filename (not full path)
	Mode    uint32 `json:"mode"`     // File mode
	Size    uint64 `json:"size"`     // File size
	Mtime   int64  `json:"mtime"`    // Modification time
	HashKey string `json:"hash_key"` // Reference to metadata bucket
	IsDir   bool   `json:"is_dir"`   // Whether this is a directory
}

const (
	bucketMetadata         = "metadata"          // File metadata storage (key: SHA-256 hash)
	bucketRepos            = "repos"             // Repository information (key: storageID)
	bucketPathIndex        = "pathindex"         // Path to hash mapping (key: "storageID:filePath", value: SHA-256 hash)
	bucketRepoLookup       = "repolookup"        // Display path to storageID mapping (key: displayPath, value: storageID)
	bucketRepoPrefixes     = "repoprefixes"      // Intermediate display-path prefixes (key: path, value: refcount)
	bucketRepoChildren     = "repochidren"       // Namespace children (key: "parent\x00child", value: refcount)
	bucketSchema           = "schema"            // Internal schema/version markers
	bucketDirMeta          = "dirmeta"           // Canonical directory metadata (key: "storageID:dirPath", value: dirMetadata)
	bucketDirEntries       = "direntry"          // One record per directory child (see direntry.go)
	bucketOwnedFiles       = "ownedfiles"        // Files owned by this node (key: "storageID:filePath", value: "1")
	bucketReplicaFiles     = "replicafiles"      // Replica file tracking (key: "storageID:filePath", value: ownerNodeID)
	bucketOnboardingStatus = "onboarding_status" // Repository onboarding status (key: storage_id, value: "true"/"false")
	bucketNodeCounters     = "nodecounters"      // Persisted node usage counters (key: "usage")
)

const (
	// repoNamespaceIndexVersion is bumped when the repository namespace index
	// layout changes. On mismatch the index is rebuilt from bucketRepoLookup.
	repoNamespaceIndexVersion = "1"
	repoNamespaceIndexKey     = "repo_namespace_index"
	// repoNamespaceIndexChunk bounds rebuild memory and transaction size.
	repoNamespaceIndexChunk = 10000
)

// makeStorageKey generates a SHA-256 hash key for database storage.
// This avoids key length limitations while ensuring uniqueness.
// Format: sha256("storageID:filePath")
func makeStorageKey(storageID, filePath string) []byte {
	compositeKey := storageID + ":" + filePath
	hash := sha256.Sum256([]byte(compositeKey))
	return []byte(hex.EncodeToString(hash[:]))
}

// makeDirMetaKey generates a canonical directory metadata key.
// Format: "storageID:dirPath"
func makeDirMetaKey(storageID, dirPath string) []byte {
	return []byte(storageID + ":" + dirPath)
}

// extractDirPath extracts the directory path from a file path.
// Returns empty string for root files.
func extractDirPath(filePath string) string {
	if filePath == "" {
		return ""
	}
	idx := strings.LastIndex(filePath, "/")
	if idx < 0 {
		return "" // Root file
	}
	return filePath[:idx]
}

// extractFileName extracts the filename from a file path.
func extractFileName(filePath string) string {
	if filePath == "" {
		return ""
	}
	idx := strings.LastIndex(filePath, "/")
	if idx < 0 {
		return filePath // Root file
	}
	return filePath[idx+1:]
}

// makeFullPath constructs the full filesystem path from displayPath and filePath.
// Example: displayPath="github.com/owner/repo", filePath="README.md" -> "github.com/owner/repo/README.md"
func makeFullPath(displayPath, filePath string) string {
	if filePath == "" {
		return displayPath
	}
	return displayPath + "/" + filePath
}

func splitOwnedFileKey(key []byte) (storageID, filePath string, ok bool) {
	parts := strings.SplitN(string(key), ":", 2)
	if len(parts) != 2 || parts[0] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// prefixScanKeys returns every key in bucket that starts with prefix. A missing
// match yields an empty slice rather than an error. Unlike GetKeys it never
// materializes keys outside the requested prefix, which keeps per-repository
// operations bounded by repository size instead of total node size.
func prefixScanKeys(tx metastore.Tx, bucket string, prefix []byte) ([][]byte, error) {
	keys, _, err := tx.PrefixScanEntries(bucket, prefix, "", 0, -1, true, false)
	if err != nil {
		if errors.Is(err, metastore.ErrPrefixScan) || errors.Is(err, metastore.ErrBucketNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return keys, nil
}

func storedMetadataSize(data []byte) (int64, error) {
	var meta storedMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return 0, err
	}
	if meta.Size > uint64(^uint64(0)>>1) {
		return 0, fmt.Errorf("metadata size overflows int64: %d", meta.Size)
	}
	return int64(meta.Size), nil
}

func loadStoredMetadataSize(tx metastore.Tx, metadataKey []byte) (int64, error) {
	value, err := tx.Get(bucketMetadata, metadataKey)
	if err != nil {
		if err == metastore.ErrKeyNotFound {
			return 0, nil
		}
		return 0, err
	}
	return storedMetadataSize(value)
}

func loadOwnedUsage(tx metastore.Tx) (int64, int64, error) {
	keys, err := tx.GetKeys(bucketOwnedFiles)
	if err != nil {
		if err == metastore.ErrBucketNotFound {
			return 0, 0, nil
		}
		return 0, 0, err
	}

	var totalFiles int64
	var totalBytes int64
	for _, key := range keys {
		storageID, filePath, ok := splitOwnedFileKey(key)
		if !ok {
			continue
		}
		size, err := loadStoredMetadataSize(tx, makeStorageKey(storageID, filePath))
		if err != nil {
			return 0, 0, err
		}
		totalFiles++
		totalBytes += size
	}

	return totalFiles, totalBytes, nil
}

// usageCounterRecord is the persisted form of the node's owned-files/bytes
// counters. Persisting it lets startup avoid an O(total files) scan.
type usageCounterRecord struct {
	TotalFiles int64 `json:"total_files"`
	OwnedBytes int64 `json:"owned_bytes"`
}

const usageCounterKey = "usage"

// loadUsageCounters reads the persisted usage counters. found is false when no
// record exists yet (fresh or pre-upgrade database), in which case the caller
// should fall back to a one-time scan.
func loadUsageCounters(tx metastore.Tx) (totalFiles, ownedBytes int64, found bool, err error) {
	value, getErr := tx.Get(bucketNodeCounters, []byte(usageCounterKey))
	if getErr != nil {
		if getErr == metastore.ErrKeyNotFound || getErr == metastore.ErrBucketNotFound {
			return 0, 0, false, nil
		}
		return 0, 0, false, getErr
	}
	var rec usageCounterRecord
	if unmarshalErr := json.Unmarshal(value, &rec); unmarshalErr != nil {
		// Treat a corrupt record as absent and let the caller rescan.
		return 0, 0, false, nil
	}
	return rec.TotalFiles, rec.OwnedBytes, true, nil
}

// persistUsageCounters stores the current atomic counters. It is called after
// each mutating operation so the persisted value drifts by at most one
// in-flight operation if the process crashes.
func (s *Server) persistUsageCounters() {
	rec := usageCounterRecord{
		TotalFiles: s.totalFiles.Load(),
		OwnedBytes: s.ownedBytes.Load(),
	}
	value, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err := s.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketNodeCounters, []byte(usageCounterKey), value, 0)
	}); err != nil {
		s.logger.Warn("failed to persist usage counters", "error", err)
	}
}

// getHashFromPath retrieves the stored hash for a given storageID:filePath from the index.
// Returns the hash and true if found, or calculates it and returns false if not cached.
func (s *Server) getHashFromPath(storageID, filePath string) ([]byte, bool) {
	indexKey := []byte(storageID + ":" + filePath)
	var hash []byte
	found := false

	s.db.View(func(tx metastore.Tx) error {
		value, err := tx.Get(bucketPathIndex, indexKey)
		if err == nil {
			hash = value
			found = true
		}
		return nil
	})

	if found {
		return hash, true
	}

	// Not in index, calculate it
	return makeStorageKey(storageID, filePath), false
}

// NewServer creates a new MonoFS server.
func NewServer(nodeID, address, dbPath, gitCacheDir string, dbSync bool, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	logger = logger.With("component", "server", "node_id", nodeID)

	// Open the embedded metadata store. Pebble is an LSM with a sorted,
	// on-disk key index and bounded caches, so the key space is not resident
	// in memory. "Buckets" are emulated as key prefixes by the store.
	db, err := metastore.Open(dbPath, metastore.Options{Sync: dbSync})
	if err != nil {
		return nil, fmt.Errorf("failed to open metadata store: %w", err)
	}

	s := &Server{
		nodeID:       nodeID,
		address:      address,
		dbPath:       dbPath,
		gitCachePath: gitCacheDir, // Kept for disk stats reporting
		startTime:    time.Now(),
		logger:       logger,
		db:           db,
		ledger:       workspaceledger.New(),
		blobNeg:      make(map[string]time.Time),
	}

	if err := s.ensureRepoNamespaceIndex(); err != nil {
		db.Close()
		return nil, fmt.Errorf("build repository namespace index: %w", err)
	}

	workspaceStateDir := filepath.Join(dbPath, "workspace-ledger")
	wsCfg := workspacestore.DefaultStoreConfig(workspaceStateDir)
	ws, wsErr := workspacestore.New(wsCfg, logger)
	if wsErr != nil {
		logger.Error("failed to initialize node ledger WAL store, falling back to in-memory ledger",
			"state_dir", workspaceStateDir,
			"error", wsErr)
	} else {
		s.workspaceStore = ws
		s.ledger = workspaceledger.NewWithWAL(ws)
		if err := ws.ReplayLedgerEntries(s.ledger.ReplayFromWAL); err != nil {
			logger.Error("failed to replay node ledger WAL, continuing with empty in-memory ledger", "error", err)
			s.ledger = workspaceledger.NewWithWAL(ws)
		}
	}

	// Initialize ownership counters. Prefer the persisted record so startup is
	// O(1); fall back to a one-time scan on fresh/pre-upgrade databases and
	// persist the result so subsequent starts are fast.
	var initialCount int64
	var initialBytes int64
	countersPersisted := false
	if err := s.db.View(func(tx metastore.Tx) error {
		count, bytes_, found, err := loadUsageCounters(tx)
		if err != nil {
			return err
		}
		if found {
			initialCount, initialBytes = count, bytes_
			countersPersisted = true
			return nil
		}
		count, bytes_, err = loadOwnedUsage(tx)
		if err != nil {
			return err
		}
		initialCount, initialBytes = count, bytes_
		return nil
	}); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to initialize ownership counters: %w", err)
	}
	s.totalFiles.Store(initialCount)
	s.ownedBytes.Store(initialBytes)
	if !countersPersisted {
		// Backfill the persisted record after the one-time scan.
		s.persistUsageCounters()
	}
	logger.Info("initialized ownership counters",
		"total_files", initialCount,
		"owned_bytes", initialBytes,
		"persisted", countersPersisted)

	return s, nil
}

// ConfigureFetcher sets up the fetcher client for external blob retrieval.
// This MUST be called after NewServer - storage nodes require fetchers for blob access.
func (s *Server) ConfigureFetcher(fetcherAddrs []string) error {
	if len(fetcherAddrs) == 0 {
		return fmt.Errorf("fetcher addresses required: storage nodes cannot operate without fetchers")
	}

	config := fetcher.DefaultClientConfig()
	config.FetcherAddresses = fetcherAddrs
	config.Transport = s.transport

	client, err := fetcher.NewClient(config, s.logger)
	if err != nil {
		return fmt.Errorf("failed to create fetcher client: %w", err)
	}

	s.SetBlobFetcher(client)

	// Initialize predictor with fetcher client for prefetch requests
	predictorConfig := DefaultPredictorConfig()
	// Ignore search indexer access patterns - they scan all files sequentially
	// which pollutes the Markov chains with non-user access patterns
	predictorConfig.IgnoreClientIDs = []string{"search-indexer"}
	s.predictor = NewPredictor(client, predictorConfig, s.logger)

	s.logger.Info("fetcher client configured",
		"fetcher_addrs", fetcherAddrs,
		"predictor_enabled", true)

	return nil
}

// SetBlobFetcher injects the blob fetcher used for content reads. Tests and
// embedders can supply their own implementation; ConfigureFetcher uses the
// gRPC client. The predictor keeps its own reference, so call
// ConfigureFetcher when prefetching is also required.
func (s *Server) SetBlobFetcher(f BlobFetcher) {
	s.blobFetcher = f
}

// GetPrefetchStats returns prefetch hit/miss statistics.
func (s *Server) GetPrefetchStats() (hits, misses uint64) {
	return s.prefetchHits.Load(), s.prefetchMisses.Load()
}

// lookupStorageID finds the storage ID for a given display path.
// Returns the storage ID and true if found, or empty string and false if not found.
func (s *Server) lookupStorageID(displayPath string) (string, bool) {
	var storageID string
	found := false

	s.db.View(func(tx metastore.Tx) error {
		value, err := tx.Get(bucketRepoLookup, []byte(displayPath))
		if err == nil {
			storageID = string(value)
			found = true
		}
		return nil
	})

	return storageID, found
}

// resolvePathToStorage converts a filesystem path to (storageID, filePath).
// It tries longest-to-shortest prefix matching against registered display paths.
// Returns storageID, filePath, and ok=true if a match is found.
func (s *Server) resolvePathToStorage(path string) (storageID, filePath string, ok bool) {
	if path == "" {
		return "", "", false
	}

	parts := strings.Split(strings.Trim(path, "/"), "/")

	// Try longest-to-shortest prefix matching
	for i := len(parts); i > 0; i-- {
		displayPath := strings.Join(parts[:i], "/")

		// Lookup: displayPath -> storageID
		storageID, exists := s.lookupStorageID(displayPath)
		if exists {
			var filePath string
			if i < len(parts) {
				filePath = strings.Join(parts[i:], "/")
			}
			return storageID, filePath, true
		}

		// Fallback for Go modules: try without version suffix
		// This handles repos ingested with displayPath like "google.golang.org/grpc"
		// when user requests "google.golang.org/grpc@v1.75.0/file.go"
		if strings.Contains(displayPath, "@") {
			// Locate the path segment that carries the version so the file path
			// starts after it, even when the full request path was walked.
			versioned := -1
			for j := i - 1; j >= 0; j-- {
				if strings.Contains(parts[j], "@") {
					versioned = j
					break
				}
			}
			if versioned >= 0 {
				// Extract module path without version
				// (e.g., "google.golang.org/grpc@v1.75.0" -> "google.golang.org/grpc").
				atIdx := strings.LastIndex(parts[versioned], "@")
				moduleParts := append([]string(nil), parts[:versioned]...)
				moduleParts = append(moduleParts, parts[versioned][:atIdx])
				modulePathOnly := strings.Join(moduleParts, "/")
				storageID, exists := s.lookupStorageID(modulePathOnly)
				if exists {
					return storageID, strings.Join(parts[versioned+1:], "/"), true
				}
			}
		}
	}

	return "", "", false
}

// repoExistsByStorageIDTx checks if a repository exists within an existing transaction.
// Use this version when already inside a transaction to avoid deadlocks.
func (s *Server) repoExistsByStorageIDTx(tx metastore.Tx, storageID string) bool {
	_, err := tx.Get(bucketRepos, []byte(storageID))
	return err == nil
}

func encodeRefCount(value uint64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], value)
	return buf[:]
}

func decodeRefCount(value []byte) uint64 {
	if len(value) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(value)
}

func incrementRepoIndexRef(tx metastore.Tx, bucket string, key []byte) error {
	value, err := tx.Get(bucket, key)
	switch {
	case err == nil:
		return tx.Put(bucket, key, encodeRefCount(decodeRefCount(value)+1), 0)
	case errors.Is(err, metastore.ErrKeyNotFound):
		return tx.Put(bucket, key, encodeRefCount(1), 0)
	default:
		return err
	}
}

func decrementRepoIndexRef(tx metastore.Tx, bucket string, key []byte) error {
	value, err := tx.Get(bucket, key)
	if errors.Is(err, metastore.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	count := decodeRefCount(value)
	if count <= 1 {
		return tx.Delete(bucket, key)
	}
	return tx.Put(bucket, key, encodeRefCount(count-1), 0)
}

// addRepositoryNamespaceIndexTx records the display-path hierarchy for a
// repository so lookups and directory listings never have to scan all repos.
func addRepositoryNamespaceIndexTx(tx metastore.Tx, displayPath string) error {
	displayPath = strings.Trim(displayPath, "/")
	if displayPath == "" {
		return nil
	}
	parts := strings.Split(displayPath, "/")

	// Every ancestor prefix is an intermediate directory.
	for i := 1; i < len(parts); i++ {
		prefix := strings.Join(parts[:i], "/")
		if err := incrementRepoIndexRef(tx, bucketRepoPrefixes, []byte(prefix)); err != nil {
			return err
		}
	}

	// Every parent/child pair is a namespace edge.
	for i := 0; i < len(parts); i++ {
		parent := strings.Join(parts[:i], "/")
		key := parent + "\x00" + parts[i]
		if err := incrementRepoIndexRef(tx, bucketRepoChildren, []byte(key)); err != nil {
			return err
		}
	}
	return nil
}

// removeRepositoryNamespaceIndexTx removes a repository's hierarchy entries.
func removeRepositoryNamespaceIndexTx(tx metastore.Tx, displayPath string) error {
	displayPath = strings.Trim(displayPath, "/")
	if displayPath == "" {
		return nil
	}
	parts := strings.Split(displayPath, "/")

	for i := 1; i < len(parts); i++ {
		prefix := strings.Join(parts[:i], "/")
		if err := decrementRepoIndexRef(tx, bucketRepoPrefixes, []byte(prefix)); err != nil {
			return err
		}
	}
	for i := 0; i < len(parts); i++ {
		parent := strings.Join(parts[:i], "/")
		key := parent + "\x00" + parts[i]
		if err := decrementRepoIndexRef(tx, bucketRepoChildren, []byte(key)); err != nil {
			return err
		}
	}
	return nil
}

// ensureRepoNamespaceIndex builds the namespace index once when it is missing
// or stale. The rebuild is a single pass over bucketRepoLookup, so it is safe
// to run on an existing database.
func (s *Server) ensureRepoNamespaceIndex() error {
	var current string
	if err := s.db.View(func(tx metastore.Tx) error {
		value, err := tx.Get(bucketSchema, []byte(repoNamespaceIndexKey))
		if err != nil {
			if errors.Is(err, metastore.ErrKeyNotFound) {
				return nil
			}
			return err
		}
		current = string(value)
		return nil
	}); err != nil {
		return err
	}
	if current == repoNamespaceIndexVersion {
		return nil
	}

	// Clear the index in bounded chunks so a large existing database does not
	// require one enormous write batch at startup.
	for _, bucket := range []string{bucketRepoPrefixes, bucketRepoChildren} {
		for {
			cleared := 0
			if err := s.db.Update(func(tx metastore.Tx) error {
				var keys [][]byte
				if err := tx.ScanPrefix(bucket, nil, func(key, _ []byte) error {
					keys = append(keys, append([]byte(nil), key...))
					if len(keys) >= repoNamespaceIndexChunk {
						return metastore.ErrStopIteration
					}
					return nil
				}); err != nil {
					return err
				}
				for _, key := range keys {
					if err := tx.Delete(bucket, key); err != nil && err != metastore.ErrKeyNotFound {
						return err
					}
				}
				cleared = len(keys)
				return nil
			}); err != nil {
				return err
			}
			if cleared == 0 {
				break
			}
		}
	}

	// Rebuild from bucketRepoLookup in chunks. The schema marker is written
	// last, so a crash mid-rebuild simply restarts the rebuild on next start.
	var lower []byte
	for {
		displayPaths := make([]string, 0, repoNamespaceIndexChunk)
		var lastKey []byte
		if err := s.db.View(func(tx metastore.Tx) error {
			return tx.ScanRange(bucketRepoLookup, lower, nil, func(key, _ []byte) error {
				displayPaths = append(displayPaths, string(key))
				lastKey = append(lastKey[:0], key...)
				if len(displayPaths) >= repoNamespaceIndexChunk {
					return metastore.ErrStopIteration
				}
				return nil
			})
		}); err != nil {
			return err
		}
		if len(displayPaths) == 0 {
			break
		}
		if err := s.db.Update(func(tx metastore.Tx) error {
			for _, displayPath := range displayPaths {
				if err := addRepositoryNamespaceIndexTx(tx, displayPath); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		lower = append(append([]byte(nil), lastKey...), 0x00)
	}

	return s.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketSchema, []byte(repoNamespaceIndexKey), []byte(repoNamespaceIndexVersion), 0)
	})
}

// isIntermediateDir checks if a path is an intermediate directory (prefix of any repo).
// Results are cached in memory to avoid repeated database lookups.
//
// CRITICAL: This function MUST use bucketRepoPrefixes (not bucketRepos) because:
// - bucketRepoLookup: key = display_path (e.g., "github.com/user/repo")
// - bucketRepos: key = storage_id (SHA256 hash, e.g., "a7f3b2c...")
// When checking if "github_com" is a prefix, we need to compare against display paths,
// not SHA256 hashes. Using bucketRepos would cause all intermediate directory lookups to fail.
//
// Test coverage: See TestIsIntermediateDir in lookup_test.go
func (s *Server) isIntermediateDir(path string) bool {
	path = strings.Trim(path, "/")
	if path == "" {
		return false
	}
	// Check cache first. Only positive results are cached: negative results
	// are per-file and would otherwise grow without bound.
	if cached, ok := s.intermediateDirCache.Load(path); ok {
		return cached.(bool)
	}

	isIntermediate := false
	s.db.View(func(tx metastore.Tx) error {
		_, err := tx.Get(bucketRepoPrefixes, []byte(path))
		isIntermediate = err == nil
		return nil
	})

	if isIntermediate {
		s.intermediateDirCache.Store(path, true)
	}
	return isIntermediate
}

// Checkpoint writes a consistent metadata checkpoint to dir. It is used by
// the admin endpoint so a backup job can snapshot a live storage node.
func (s *Server) Checkpoint(dir string) error {
	return s.db.Checkpoint(dir)
}

// Register registers the server with a gRPC server.
func (s *Server) Register(grpcServer *grpc.Server) {
	pb.RegisterMonoFSServer(grpcServer, s)
}

// RegisterRepository registers repository metadata on this node.
// This is called by the router BEFORE file ingestion to ensure all nodes
// know about the repository and can resolve display paths.
func (s *Server) RegisterRepository(ctx context.Context, req *pb.RegisterRepositoryRequest) (*pb.RegisterRepositoryResponse, error) {
	s.logger.Info("registering repository",
		"storage_id", req.StorageId,
		"display_path", req.DisplayPath,
		"source", req.Source)
	storageBackend := registerRepositoryStorageBackend(req)

	// Store repository info in database
	err := s.db.Update(func(tx metastore.Tx) error {
		// Check if already registered
		if s.repoExistsByStorageIDTx(tx, req.StorageId) {
			// Repository already exists — update GuardianURL if a new one is provided.
			if req.GuardianUrl != "" || storageBackend != "" || req.Source != "" {
				value, err := tx.Get(bucketRepos, []byte(req.StorageId))
				if err != nil {
					return nil // can't read, skip update
				}
				var existing repoInfo
				if err := json.Unmarshal(value, &existing); err != nil {
					return nil
				}
				updated := false
				if req.Source != "" && existing.RepoURL != req.Source {
					existing.RepoURL = req.Source
					updated = true
				}
				if req.GuardianUrl != "" && existing.GuardianURL != req.GuardianUrl {
					existing.GuardianURL = req.GuardianUrl
					updated = true
				}
				if storageBackend != "" && existing.StorageBackend != storageBackend {
					existing.StorageBackend = storageBackend
					updated = true
				}
				// Re-ingestion must refresh the Git commit metadata. Otherwise the
				// UI and watcher keep reporting the commit from the first ingest
				// even though the files on the node are new.
				if req.CommitHash != "" && existing.CommitHash != req.CommitHash {
					existing.CommitHash = req.CommitHash
					updated = true
				}
				if req.CommitTime != 0 && existing.CommitTime != req.CommitTime {
					existing.CommitTime = req.CommitTime
					updated = true
				}
				if req.CommitMessage != "" && existing.CommitMessage != req.CommitMessage {
					existing.CommitMessage = req.CommitMessage
					updated = true
				}
				if updated {
					updatedValue, err := json.Marshal(existing)
					if err != nil {
						return nil
					}
					_ = tx.Put(bucketRepos, []byte(req.StorageId), updatedValue, 0)
				}
			}
			s.logger.Debug("repository already registered", "storage_id", req.StorageId)
			return nil
		}

		// Store repo metadata
		info := &repoInfo{
			StorageID:      req.StorageId,
			DisplayPath:    req.DisplayPath,
			RepoURL:        req.Source,
			Branch:         "", // Branch will be set during file ingestion
			CommitHash:     req.CommitHash,
			CommitTime:     req.CommitTime,
			CommitMessage:  req.CommitMessage,
			FetchType:      req.FetchType.String(),
			StorageBackend: storageBackend,
			GuardianURL:    req.GuardianUrl,
		}
		repoKey := []byte(req.StorageId)
		repoValue, err := json.Marshal(info)
		if err != nil {
			return fmt.Errorf("marshal repo info: %w", err)
		}

		if err := tx.Put(bucketRepos, repoKey, repoValue, 0); err != nil {
			return fmt.Errorf("store repo info: %w", err)
		}

		// Store display path → storage_id mapping for reverse lookup
		lookupKey := []byte(req.DisplayPath)
		if err := tx.Put(bucketRepoLookup, lookupKey, []byte(req.StorageId), 0); err != nil {
			return fmt.Errorf("store path lookup: %w", err)
		}
		if err := addRepositoryNamespaceIndexTx(tx, req.DisplayPath); err != nil {
			return fmt.Errorf("index repository namespace: %w", err)
		}

		s.logger.Info("repository registered successfully",
			"storage_id", req.StorageId,
			"display_path", req.DisplayPath)

		return nil
	})

	if err != nil {
		s.logger.Error("failed to register repository", "error", err)
		return &pb.RegisterRepositoryResponse{
			Success: false,
			Message: err.Error(),
		}, err
	}

	// Verify registration by reading it back
	var verifyInfo repoInfo
	verifyErr := s.db.View(func(tx metastore.Tx) error {
		value, err := tx.Get(bucketRepos, []byte(req.StorageId))
		if err != nil {
			return err
		}
		return json.Unmarshal(value, &verifyInfo)
	})

	if verifyErr != nil {
		s.logger.Error("registration verification failed - repo not found after writing",
			"storage_id", req.StorageId,
			"error", verifyErr)
		return &pb.RegisterRepositoryResponse{
			Success: false,
			Message: fmt.Sprintf("registration verification failed: %v", verifyErr),
		}, verifyErr
	}

	s.logger.Info("repository registration verified",
		"storage_id", req.StorageId,
		"display_path", verifyInfo.DisplayPath)

	// Invalidate intermediate directory cache for all path components
	parts := strings.Split(req.DisplayPath, "/")
	for i := 1; i < len(parts); i++ {
		prefix := strings.Join(parts[:i], "/")
		s.intermediateDirCache.Delete(prefix)
	}

	return &pb.RegisterRepositoryResponse{
		Success: true,
		Message: "repository registered",
	}, nil
}

// IngestFile stores file metadata from router ingestion.
func (s *Server) IngestFile(ctx context.Context, req *pb.IngestFileRequest) (*pb.IngestFileResponse, error) {
	serverOpsTotal.WithLabelValues("ingest").Inc()
	meta := req.Metadata

	storageID := meta.StorageId
	displayPath := meta.DisplayPath

	if storageID == "" || displayPath == "" {
		return &pb.IngestFileResponse{Success: false},
			fmt.Errorf("storage_id and display_path are required")
	}
	storageBackend := s.repositoryStorageBackend(storageID, meta.GetBackendMetadata()["storage_backend"])
	if storageBackend == storageBackendKVS {
		if err := s.ensureRepositoryRegistration(storageID, displayPath, meta.Source, meta.Ref, storageBackend); err != nil {
			return &pb.IngestFileResponse{Success: false}, err
		}
		_, _, err := s.ingestKVSFiles(ctx, displayPath, []*pb.FileMetadata{meta})
		if err != nil {
			return &pb.IngestFileResponse{Success: false}, err
		}
		return &pb.IngestFileResponse{Success: true}, nil
	}
	if storageBackend == storageBackendCfg {
		if err := s.ensureRepositoryRegistration(storageID, displayPath, meta.Source, meta.Ref, storageBackend); err != nil {
			return &pb.IngestFileResponse{Success: false}, err
		}
		_, _, err := s.ingestCfgFiles(ctx, displayPath, []*pb.FileMetadata{meta})
		if err != nil {
			return &pb.IngestFileResponse{Success: false}, err
		}
		return &pb.IngestFileResponse{Success: true}, nil
	}

	s.logger.Info("ingesting file",
		"path", meta.Path,
		"display_path", displayPath,
		"storage_id", storageID,
		"size", meta.Size,
		"mode", fmt.Sprintf("0%o", meta.Mode),
		"blob_hash", meta.BlobHash)

	// Generate SHA-256 hash key from storageID:filePath
	key := makeStorageKey(storageID, meta.Path)
	fullPath := makeFullPath(displayPath, meta.Path)
	isDir := meta.BackendMetadata["file_type"] == "1"

	s.logger.Info("storing key",
		"hash_key", string(key),
		"full_path", fullPath,
		"storage_id", storageID,
		"display_path", displayPath,
		"file_path", meta.Path)

	stored := storedMetadata{
		Path:        fullPath,
		StorageID:   storageID,
		DisplayPath: displayPath,
		FilePath:    meta.Path,
		Size:        meta.Size,
		Mode:        meta.Mode,
		Mtime:       meta.Mtime,
		BlobHash:    meta.BlobHash,
		Branch:      meta.Ref,
		RepoURL:     meta.Source,
		IsDir:       isDir,
	}

	value, err := json.Marshal(stored)
	if err != nil {
		s.logger.Error("failed to marshal metadata", "error", err, "path", meta.Path)
		return &pb.IngestFileResponse{Success: false}, err
	}

	// Store in NutsDB (metadata, path index, repo info, and directory index)
	var newFiles int64
	var usedBytesDelta int64
	err = s.db.Update(func(tx metastore.Tx) error {
		ownershipKey := []byte(storageID + ":" + meta.Path)
		_, ownershipErr := tx.Get(bucketOwnedFiles, ownershipKey)
		fileExists := (ownershipErr == nil)
		var oldSize int64
		if fileExists {
			oldSize, err = loadStoredMetadataSize(tx, key)
			if err != nil {
				return fmt.Errorf("load previous metadata size: %w", err)
			}
		}

		// 1. Store metadata with hash key
		if err := tx.Put(bucketMetadata, key, value, 0); err != nil {
			return err
		}

		// 2. Store path-to-hash mapping for fast lookups
		indexKey := []byte(storageID + ":" + meta.Path)
		if err := tx.Put(bucketPathIndex, indexKey, key, 0); err != nil {
			return err
		}

		// 3. Update directory index incrementally for single-file operations
		// This provides immediate directory consistency for single file ingestion
		// (Batch operations skip this for performance - see IngestFileBatch)
		if err := s.updateDirectoryIndexHierarchy(tx, storageID, meta.Path, key, meta.Mode, meta.Size, meta.Mtime, isDir); err != nil {
			s.logger.Warn("failed to update directory index",
				"storage_id", storageID,
				"path", meta.Path,
				"error", err)
			// Don't fail the entire operation - directory index can be rebuilt
		}

		// 4. Store or update repo info - always update to ensure branch is set
		// This handles the case where RegisterRepository was called first without branch
		repoKey := []byte(storageID)
		existingRepoData, existsErr := tx.Get(bucketRepos, repoKey)
		isNewRepo := existsErr == metastore.ErrKeyNotFound

		// Build repo info - if existing, preserve repo-level fields not carried
		// by a single-file write so IngestFile does not erase metadata such as
		// the resolved commit, fetch type, or backend set by RegisterRepository.
		info := &repoInfo{
			StorageID:   storageID,
			DisplayPath: displayPath,
			Branch:      meta.Ref,
			RepoURL:     meta.Source,
		}

		if !isNewRepo && existsErr == nil {
			var existing repoInfo
			if json.Unmarshal(existingRepoData, &existing) == nil {
				info.CommitHash = existing.CommitHash
				info.CommitTime = existing.CommitTime
				info.CommitMessage = existing.CommitMessage
				info.FetchType = existing.FetchType
				info.StorageBackend = existing.StorageBackend
				info.GuardianURL = existing.GuardianURL
				if existing.Branch != "" {
					// Keep existing branch.
					info.Branch = existing.Branch
				} else if meta.Ref != "" {
					s.logger.Info("updating repo branch",
						"storage_id", storageID,
						"branch", meta.Ref)
				}
				if meta.Source == "" {
					info.RepoURL = existing.RepoURL
				}
			}
		}

		repoValue, _ := json.Marshal(info)
		if err := tx.Put(bucketRepos, repoKey, repoValue, 0); err != nil {
			return err
		}

		if isNewRepo {
			// 5. Store display path lookup mapping for new repos
			lookupKey := []byte(displayPath)
			if err := tx.Put(bucketRepoLookup, lookupKey, []byte(storageID), 0); err != nil {
				return err
			}
			if err := addRepositoryNamespaceIndexTx(tx, displayPath); err != nil {
				return err
			}

			s.logger.Info("registered new repository",
				"storage_id", storageID,
				"display_path", displayPath,
				"source", meta.Source)
		}

		// 6. Mark repository as NOT fully onboarded yet (ingestion in progress)
		// Router will mark it as onboarded after all files are ingested
		onboardKey := []byte(storageID)
		_, onboardErr := tx.Get(bucketOnboardingStatus, onboardKey)
		if onboardErr == metastore.ErrKeyNotFound {
			// First file for this repo - mark as pending onboarding
			if err := tx.Put(bucketOnboardingStatus, onboardKey, []byte("false"), 0); err != nil {
				return err
			}
		}

		// 7. Mark this file as owned by this node
		if err := tx.Put(bucketOwnedFiles, ownershipKey, []byte("1"), 0); err != nil {
			return fmt.Errorf("mark file ownership: %w", err)
		}

		if fileExists {
			usedBytesDelta = int64(meta.Size) - oldSize
		} else {
			newFiles = 1
			usedBytesDelta = int64(meta.Size)
		}

		return nil
	})

	if err != nil {
		s.logger.Error("failed to store metadata in db", "error", err, "key", string(key))
		return &pb.IngestFileResponse{Success: false}, err
	}

	s.logger.Info("file ingested successfully", "path", meta.Path, "key", string(key))
	if newFiles != 0 {
		s.totalFiles.Add(newFiles)
	}
	if usedBytesDelta != 0 {
		s.ownedBytes.Add(usedBytesDelta)
	}
	s.persistUsageCounters()
	serverIngestFilesTotal.Inc()
	serverIngestBytesTotal.Add(float64(meta.Size))

	// Invalidate intermediate directory cache for all prefixes
	parts := strings.Split(displayPath, "/")
	for i := 1; i < len(parts); i++ {
		prefix := strings.Join(parts[:i], "/")
		s.intermediateDirCache.Delete(prefix)
	}

	return &pb.IngestFileResponse{Success: true}, nil
}

// IngestFileBatch stores multiple file metadata in a single database transaction.
// This is significantly faster than calling IngestFile repeatedly (10-50x improvement).
func (s *Server) IngestFileBatch(ctx context.Context, req *pb.IngestFileBatchRequest) (*pb.IngestFileBatchResponse, error) {
	start := time.Now()
	defer observeServerOp("ingest_batch", start)
	serverOpsTotal.WithLabelValues("ingest_batch").Inc()
	if len(req.Files) == 0 {
		return &pb.IngestFileBatchResponse{
			Success:       true,
			FilesIngested: 0,
			FilesFailed:   0,
		}, nil
	}

	storageID := req.StorageId
	displayPath := req.DisplayPath
	repoURL := req.Source
	branch := req.Ref
	storageBackend := ""
	for _, meta := range req.Files {
		if meta == nil {
			continue
		}
		storageBackend = s.repositoryStorageBackend(storageID, meta.GetBackendMetadata()["storage_backend"])
		if storageBackend != "" {
			break
		}
	}
	if storageBackend == storageBackendKVS {
		if err := s.ensureRepositoryRegistration(storageID, displayPath, repoURL, branch, storageBackend); err != nil {
			return &pb.IngestFileBatchResponse{Success: false, ErrorMessage: err.Error()}, err
		}
		filesIngested, filesFailed, err := s.ingestKVSFiles(ctx, displayPath, req.Files)
		if err != nil {
			return &pb.IngestFileBatchResponse{Success: false, FilesIngested: filesIngested, FilesFailed: filesFailed, ErrorMessage: err.Error()}, err
		}
		return &pb.IngestFileBatchResponse{Success: true, FilesIngested: filesIngested, FilesFailed: filesFailed}, nil
	}
	if storageBackend == storageBackendCfg {
		if err := s.ensureRepositoryRegistration(storageID, displayPath, repoURL, branch, storageBackend); err != nil {
			return &pb.IngestFileBatchResponse{Success: false, ErrorMessage: err.Error()}, err
		}
		filesIngested, filesFailed, err := s.ingestCfgFiles(ctx, displayPath, req.Files)
		if err != nil {
			return &pb.IngestFileBatchResponse{Success: false, FilesIngested: filesIngested, FilesFailed: filesFailed, ErrorMessage: err.Error()}, err
		}
		return &pb.IngestFileBatchResponse{Success: true, FilesIngested: filesIngested, FilesFailed: filesFailed}, nil
	}

	s.logger.Info("ingesting file batch",
		"batch_size", len(req.Files),
		"storage_id", storageID,
		"display_path", displayPath)

	// Pre-serialize all metadata to avoid doing it inside transaction
	type preparedFile struct {
		key           []byte
		value         []byte
		indexKey      []byte
		filePath      string
		ownershipKey  []byte
		blobHash      string
		inlineContent []byte
		mode          uint32
		size          uint64
		mtime         int64
		isDir         bool
	}

	prepared := make([]preparedFile, 0, len(req.Files))

	// Separate dir-hint-only entries from real files.
	// Dir-hint entries update the directory index without storing metadata/ownership.
	type dirHintFile struct {
		filePath string
		mode     uint32
		size     uint64
		mtime    int64
		hashKey  []byte
		isDir    bool
	}
	var dirHints []dirHintFile

	// Prepare all files (serialize JSON outside transaction)
	for _, meta := range req.Files {
		// Dir-hint entries only update the directory index.
		if meta.BackendMetadata["dir_hint"] == "true" {
			dirHints = append(dirHints, dirHintFile{
				filePath: meta.Path,
				mode:     meta.Mode,
				size:     meta.Size,
				mtime:    meta.Mtime,
				hashKey:  makeStorageKey(storageID, meta.Path),
				isDir:    meta.BackendMetadata["file_type"] == "1",
			})
			continue
		}

		key := makeStorageKey(storageID, meta.Path)
		fullPath := makeFullPath(displayPath, meta.Path)

		isDir := meta.BackendMetadata["file_type"] == "1"

		stored := storedMetadata{
			Path:        fullPath,
			StorageID:   storageID,
			DisplayPath: displayPath,
			FilePath:    meta.Path,
			Size:        meta.Size,
			Mode:        meta.Mode,
			Mtime:       meta.Mtime,
			BlobHash:    meta.BlobHash,
			Branch:      branch,
			RepoURL:     repoURL,
			IsDir:       isDir,
		}

		value, err := json.Marshal(stored)
		if err != nil {
			s.logger.Error("failed to marshal metadata", "error", err, "path", meta.Path)
			continue
		}

		indexKey := []byte(storageID + ":" + meta.Path)
		ownershipKey := []byte(storageID + ":" + meta.Path)

		prepared = append(prepared, preparedFile{
			key:           key,
			value:         value,
			indexKey:      indexKey,
			filePath:      meta.Path,
			ownershipKey:  ownershipKey,
			blobHash:      meta.BlobHash,
			inlineContent: meta.InlineContent,
			mode:          meta.Mode,
			size:          meta.Size,
			mtime:         meta.Mtime,
			isDir:         isDir,
		})
	}

	// Single database transaction for ALL files
	var filesIngested int64
	var filesFailed int64
	var newFiles int64
	var usedBytesDelta int64

	err := s.db.Update(func(tx metastore.Tx) error {
		// Store or update repository info - always update to ensure branch is set
		repoKey := []byte(storageID)
		existingRepoData, existsErr := tx.Get(bucketRepos, repoKey)
		isNewRepo := existsErr == metastore.ErrKeyNotFound

		info := &repoInfo{
			StorageID:      storageID,
			DisplayPath:    displayPath,
			Branch:         branch,
			RepoURL:        repoURL,
			StorageBackend: storageBackend,
		}

		// If repo exists but branch is empty and we have a branch, update it
		if !isNewRepo && existsErr == nil {
			var existing repoInfo
			if json.Unmarshal(existingRepoData, &existing) == nil {
				// Preserve commit info from existing registration
				info.CommitHash = existing.CommitHash
				info.CommitTime = existing.CommitTime
				info.CommitMessage = existing.CommitMessage
				info.FetchType = existing.FetchType
				info.StorageBackend = existing.StorageBackend
				info.GuardianURL = existing.GuardianURL
				if existing.Branch == "" && branch != "" {
					s.logger.Info("updating repo branch in batch",
						"storage_id", storageID,
						"branch", branch)
				} else if existing.Branch != "" {
					info.Branch = existing.Branch
				}
			}
		}

		repoValue, _ := json.Marshal(info)
		if err := tx.Put(bucketRepos, repoKey, repoValue, 0); err != nil {
			return fmt.Errorf("store repo info: %w", err)
		}

		if isNewRepo {
			// Store display path lookup mapping
			lookupKey := []byte(displayPath)
			if err := tx.Put(bucketRepoLookup, lookupKey, []byte(storageID), 0); err != nil {
				return fmt.Errorf("store repo lookup: %w", err)
			}
			if err := addRepositoryNamespaceIndexTx(tx, displayPath); err != nil {
				return fmt.Errorf("index repository namespace: %w", err)
			}

			// Mark as pending onboarding
			onboardKey := []byte(storageID)
			if err := tx.Put(bucketOnboardingStatus, onboardKey, []byte("false"), 0); err != nil {
				return fmt.Errorf("store onboarding status: %w", err)
			}

			s.logger.Info("registered new repository in batch",
				"storage_id", storageID,
				"display_path", displayPath)
		}

		// Accumulate directory-index mutations for the whole batch and flush
		// once per touched directory, keeping memory bounded by batch size.
		pendingDirEntries := make(map[string]dirIndexEntry)

		// Batch insert all files
		for _, pf := range prepared {
			// Check if file already exists
			_, existErr := tx.Get(bucketOwnedFiles, pf.ownershipKey)
			fileExists := (existErr == nil)
			var oldSize int64
			if fileExists {
				size, sizeErr := loadStoredMetadataSize(tx, pf.key)
				if sizeErr != nil {
					s.logger.Error("failed to load previous metadata size", "error", sizeErr, "path", pf.filePath)
					filesFailed++
					continue
				}
				oldSize = size
			}

			// Store metadata
			if err := tx.Put(bucketMetadata, pf.key, pf.value, 0); err != nil {
				s.logger.Error("failed to store metadata", "error", err, "path", pf.filePath)
				filesFailed++
				continue
			}

			// Store path index
			if err := tx.Put(bucketPathIndex, pf.indexKey, pf.key, 0); err != nil {
				s.logger.Error("failed to store path index", "error", err, "path", pf.filePath)
				filesFailed++
				continue
			}

			// Mark ownership
			if err := tx.Put(bucketOwnedFiles, pf.ownershipKey, []byte("1"), 0); err != nil {
				s.logger.Error("failed to mark ownership", "error", err, "path", pf.filePath)
				filesFailed++
				continue
			}
			if err := s.upsertDirectoryHierarchy(tx, storageID, pf.filePath, pf.mode, pf.mtime, pf.isDir); err != nil {
				s.logger.Error("failed to store canonical directories", "error", err, "path", pf.filePath)
				filesFailed++
				continue
			}
			accumulateDirectoryIndexEntry(pendingDirEntries, storageID, pf.filePath, pf.mode, pf.size, pf.mtime, pf.isDir, string(pf.key))

			if filesIngested < 3 { // Log first 3 keys for debugging
				s.logger.Info("stored ownership key", "key", string(pf.ownershipKey))
			}

			filesIngested++
			if !fileExists {
				newFiles++
			}
			usedBytesDelta += int64(pf.size) - oldSize
		}

		// Process dir-hint entries: update the directory index for files
		// owned by other nodes so this node has a complete dir listing.
		for _, dh := range dirHints {
			if err := s.upsertDirectoryHierarchy(tx, storageID, dh.filePath, dh.mode, dh.mtime, dh.isDir); err != nil {
				return fmt.Errorf("store canonical directories from dir hint %q: %w", dh.filePath, err)
			}
			accumulateDirectoryIndexEntry(pendingDirEntries, storageID, dh.filePath, dh.mode, dh.size, dh.mtime, dh.isDir, string(dh.hashKey))
		}
		if len(dirHints) > 0 {
			s.logger.Info("processed dir hints",
				"storage_id", storageID,
				"hint_files", len(dirHints))
		}

		// Flush accumulated directory-index entries (batch files + hints) once
		// per touched directory.
		if err := flushDirectoryIndexEntries(tx, pendingDirEntries); err != nil {
			return err
		}

		return nil
	})

	if err != nil {
		s.logger.Error("batch transaction failed", "error", err)
		return &pb.IngestFileBatchResponse{
			Success:       false,
			FilesIngested: filesIngested,
			FilesFailed:   int64(len(req.Files)) - filesIngested,
			ErrorMessage:  err.Error(),
		}, err
	}

	// Update file count
	s.totalFiles.Add(newFiles)
	if usedBytesDelta != 0 {
		s.ownedBytes.Add(usedBytesDelta)
	}
	s.persistUsageCounters()

	s.logger.Info("batch ingestion completed",
		"files_ingested", filesIngested,
		"files_failed", filesFailed,
		"new_files", newFiles)
	serverIngestFilesTotal.Add(float64(filesIngested))
	for _, pf := range prepared {
		serverIngestBytesTotal.Add(float64(pf.size))
	}

	// Forward blob content to fetchers synchronously.
	// We must wait for blobs to be stored before returning, otherwise
	// subsequent Read requests may fail with "blob not found" (EIO).
	if s.blobFetcher != nil {
		blobsToForward := make(map[string][]byte)
		for _, pf := range prepared {
			if len(pf.inlineContent) > 0 && pf.blobHash != "" {
				blobsToForward[pf.blobHash] = pf.inlineContent
			}
		}
		if len(blobsToForward) > 0 {
			fwdCtx, fwdCancel := context.WithTimeout(ctx, 120*time.Second)
			defer fwdCancel()
			stored, failed, fwdErr := s.blobFetcher.StoreBlobBatch(fwdCtx, storageID, blobsToForward)
			if fwdErr != nil {
				s.logger.Error("failed to forward blobs to fetcher",
					"error", fwdErr,
					"stored", stored,
					"failed", failed,
					"total", len(blobsToForward))
				return &pb.IngestFileBatchResponse{
					Success:       false,
					FilesIngested: filesIngested,
					FilesFailed:   int64(len(blobsToForward)),
				}, fmt.Errorf("blob forwarding to fetcher failed: %w", fwdErr)
			}
			s.logger.Info("forwarded blobs to fetcher",
				"stored", stored,
				"failed", failed,
				"total", len(blobsToForward))
		}
	}

	// Invalidate intermediate directory cache (batch operation)
	parts := strings.Split(displayPath, "/")
	for i := 1; i < len(parts); i++ {
		prefix := strings.Join(parts[:i], "/")
		s.intermediateDirCache.Delete(prefix)
	}

	return &pb.IngestFileBatchResponse{
		Success:       true,
		FilesIngested: filesIngested,
		FilesFailed:   filesFailed,
	}, nil
}

// IngestReplicaBatch stores replica metadata for failover purposes.
// Unlike IngestFileBatch (which stores primary ownership), this stores backup copies
// in bucketReplicaFiles so they can be used for instant failover.
func (s *Server) IngestReplicaBatch(ctx context.Context, req *pb.IngestReplicaBatchRequest) (*pb.IngestReplicaBatchResponse, error) {
	if len(req.Files) == 0 {
		return &pb.IngestReplicaBatchResponse{
			Success:         true,
			FilesReplicated: 0,
			FilesFailed:     0,
		}, nil
	}

	storageID := req.StorageId
	displayPath := req.DisplayPath
	primaryNodeID := req.PrimaryNodeId
	repoURL := req.Source
	branch := req.Ref
	storageBackend := ""
	for _, meta := range req.Files {
		if meta == nil {
			continue
		}
		storageBackend = s.repositoryStorageBackend(storageID, meta.GetBackendMetadata()["storage_backend"])
		if storageBackend != "" {
			break
		}
	}
	if storageBackend == storageBackendKVS {
		return &pb.IngestReplicaBatchResponse{Success: true, FilesReplicated: 0, FilesFailed: 0}, nil
	}

	s.logger.Info("ingesting replica batch",
		"batch_size", len(req.Files),
		"storage_id", storageID,
		"display_path", displayPath,
		"primary_node", primaryNodeID)

	// Pre-serialize all metadata
	type preparedReplica struct {
		metadataKey []byte
		metadataVal []byte
		replicaKey  []byte
		replicaVal  []byte
		filePath    string
	}

	prepared := make([]preparedReplica, 0, len(req.Files))

	for _, meta := range req.Files {
		// Metadata storage (same as primary, for serving during failover)
		metadataKey := makeStorageKey(storageID, meta.Path)
		fullPath := makeFullPath(displayPath, meta.Path)

		stored := storedMetadata{
			Path:        fullPath,
			StorageID:   storageID,
			DisplayPath: displayPath,
			FilePath:    meta.Path,
			Size:        meta.Size,
			Mode:        meta.Mode,
			Mtime:       meta.Mtime,
			BlobHash:    meta.BlobHash,
			Branch:      branch,
			RepoURL:     repoURL,
			IsDir:       false,
		}

		metadataVal, err := json.Marshal(stored)
		if err != nil {
			s.logger.Error("failed to marshal replica metadata", "error", err, "path", meta.Path)
			continue
		}

		// Replica tracking (key: "storageID:filePath:primary:nodeID")
		replicaKey := makeReplicaKey(storageID, meta.Path, primaryNodeID)
		replicaVal, _ := json.Marshal(stored)

		prepared = append(prepared, preparedReplica{
			metadataKey: metadataKey,
			metadataVal: metadataVal,
			replicaKey:  replicaKey,
			replicaVal:  replicaVal,
			filePath:    meta.Path,
		})
	}

	// Single database transaction for all replicas
	var filesReplicated int64
	var filesFailed int64

	err := s.db.Update(func(tx metastore.Tx) error {
		// Ensure repo is registered (same as IngestFileBatch)
		repoKey := []byte(storageID)
		_, existsErr := tx.Get(bucketRepos, repoKey)
		if existsErr == metastore.ErrKeyNotFound {
			info := &repoInfo{
				StorageID:   storageID,
				DisplayPath: displayPath,
				Branch:      branch,
				RepoURL:     repoURL,
			}
			repoValue, _ := json.Marshal(info)
			if err := tx.Put(bucketRepos, repoKey, repoValue, 0); err != nil {
				return fmt.Errorf("store repo info: %w", err)
			}

			// Store display path lookup
			lookupKey := []byte(displayPath)
			if err := tx.Put(bucketRepoLookup, lookupKey, []byte(storageID), 0); err != nil {
				return fmt.Errorf("store repo lookup: %w", err)
			}
			if err := addRepositoryNamespaceIndexTx(tx, displayPath); err != nil {
				return fmt.Errorf("index repository namespace: %w", err)
			}
		}

		// Store replica metadata
		for _, pr := range prepared {
			// Store in metadata bucket (for serving during failover)
			if err := tx.Put(bucketMetadata, pr.metadataKey, pr.metadataVal, 0); err != nil {
				s.logger.Error("failed to store replica metadata", "error", err, "path", pr.filePath)
				filesFailed++
				continue
			}

			// Store in replica tracking bucket (for failover lookup)
			if err := tx.Put(bucketReplicaFiles, pr.replicaKey, pr.replicaVal, 0); err != nil {
				s.logger.Error("failed to store replica tracking", "error", err, "path", pr.filePath)
				filesFailed++
				continue
			}

			filesReplicated++
		}

		return nil
	})

	if err != nil {
		s.logger.Error("replica batch transaction failed", "error", err)
		return &pb.IngestReplicaBatchResponse{
			Success:         false,
			FilesReplicated: filesReplicated,
			FilesFailed:     int64(len(req.Files)) - filesReplicated,
			ErrorMessage:    err.Error(),
		}, err
	}

	s.logger.Info("replica batch completed",
		"files_replicated", filesReplicated,
		"files_failed", filesFailed,
		"primary_node", primaryNodeID)

	return &pb.IngestReplicaBatchResponse{
		Success:         true,
		FilesReplicated: filesReplicated,
		FilesFailed:     filesFailed,
	}, nil
}

// Authenticate implements the Authenticate RPC.
func (s *Server) Authenticate(ctx context.Context, req *pb.AuthRequest) (*pb.AuthResponse, error) {
	s.logger.Debug("authenticate", "token_len", len(req.Token))

	// Stub: accept any token
	return &pb.AuthResponse{
		Success:   true,
		SessionId: "session-" + s.nodeID,
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
	}, nil
}

// GetNodeInfo implements the GetNodeInfo RPC.
// This is called frequently (every 10s) by the router for health checks,
// so we use a cached atomic counter instead of scanning the database.
func (s *Server) GetNodeInfo(ctx context.Context, req *pb.NodeInfoRequest) (*pb.NodeInfoResponse, error) {
	// Get filesystem stats for actual total and free space
	var diskTotal, diskFree int64
	var stat syscall.Statfs_t
	if err := syscall.Statfs(s.dbPath, &stat); err == nil {
		diskTotal = int64(stat.Blocks) * int64(stat.Bsize)
		diskFree = int64(stat.Bavail) * int64(stat.Bsize) // Available to unprivileged users
	}

	// Actual disk usage: database only (blobs are on fetchers now)
	diskUsed := s.ownedBytes.Load()
	if diskUsed < 0 {
		diskUsed = 0
	}

	resp := &pb.NodeInfoResponse{
		NodeId:         s.nodeID,
		Address:        s.address,
		UptimeSeconds:  int64(time.Since(s.startTime).Seconds()),
		FilesServed:    s.filesServed.Load(),
		TotalFiles:     s.totalFiles.Load(),
		DiskUsedBytes:  diskUsed,
		DiskTotalBytes: diskTotal,
		DiskFreeBytes:  diskFree,
		Kvs:            s.currentKVSStatus(),
		LogEngine:      s.logEngineProtoStats(ctx),
	}

	return resp, nil
}

// GetPredictorStats returns predictor statistics for this node via gRPC.
func (s *Server) GetPredictorStats(ctx context.Context, req *pb.PredictorStatsRequest) (*pb.PredictorStatsResponse, error) {
	resp := &pb.PredictorStatsResponse{
		NodeId:  s.nodeID,
		Enabled: s.predictor != nil,
	}

	if s.predictor != nil {
		stats := s.predictor.GetStats()
		hits, misses := s.GetPrefetchStats()

		resp.MarkovChains = int32(stats.MarkovChains)
		resp.DirectoryMaps = int32(stats.DirectoryMaps)
		resp.Predictions = stats.Predictions
		resp.Prefetches = stats.Prefetches
		resp.PrefetchHits = stats.PrefetchHits
		resp.PrefetchMisses = int64(misses)

		total := float64(hits + misses)
		if total > 0 {
			resp.HitRate = float64(hits) / total
		}
	}

	return resp, nil
}

func repositoryRecordFromInfo(info repoInfo) *pb.RepositoryRecord {
	return &pb.RepositoryRecord{
		StorageId:     info.StorageID,
		DisplayPath:   info.DisplayPath,
		Source:        info.RepoURL,
		Ref:           info.Branch,
		CommitHash:    info.CommitHash,
		CommitTime:    info.CommitTime,
		CommitMessage: info.CommitMessage,
		GuardianUrl:   info.GuardianURL,
	}
}

func guardianPartitionRecordFromInfo(info repoInfo) *pb.GuardianPartitionRecord {
	return &pb.GuardianPartitionRecord{
		StorageId:     info.StorageID,
		DisplayPath:   info.DisplayPath,
		GuardianUrl:   info.GuardianURL,
		Source:        info.RepoURL,
		Ref:           info.Branch,
		CommitHash:    info.CommitHash,
		CommitTime:    info.CommitTime,
		CommitMessage: info.CommitMessage,
	}
}

func normalizeListPageSize(value int32, fallback, max int) int {
	size := int(value)
	if size <= 0 {
		return fallback
	}
	if max > 0 && size > max {
		return max
	}
	return size
}

// ListRepositories returns repository IDs, optionally with full records,
// filtered by display-path prefix and paginated by display path.
func (s *Server) ListRepositories(ctx context.Context, req *pb.ListRepositoriesRequest) (*pb.ListRepositoriesResponse, error) {
	prefix := req.GetPrefix()
	pageSize := int(req.GetPageSize())
	if pageSize < 0 {
		pageSize = 0
	}
	const maxPageSize = 5000
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}

	lower := []byte(prefix)
	var upper []byte
	if prefix != "" {
		upper = prefixUpperBound(lower)
	}
	// total is only known on the first page. Counting the remainder on every
	// page turns pagination into O(n^2) for the caller.
	includeTotal := req.GetPageToken() == ""
	if token := req.GetPageToken(); token != "" {
		lower = append([]byte(token), 0x00)
	}

	var (
		repoIDs  []string
		records  []*pb.RepositoryRecord
		total    int64
		pageFull bool
		hasMore  bool
		lastKey  string
	)
	if !includeTotal {
		total = -1
	}
	err := s.db.View(func(tx metastore.Tx) error {
		return tx.ScanRange(bucketRepoLookup, lower, upper, func(key, value []byte) error {
			displayPath := string(key)
			if prefix != "" && !strings.HasPrefix(displayPath, prefix) {
				return nil
			}
			if includeTotal {
				total++
			}
			if pageSize > 0 && pageFull {
				hasMore = true
				if !includeTotal {
					return metastore.ErrStopIteration
				}
				return nil
			}

			repoIDs = append(repoIDs, string(value))
			if req.GetIncludeDetails() {
				raw, getErr := tx.Get(bucketRepos, value)
				if getErr == nil {
					var info repoInfo
					if json.Unmarshal(raw, &info) == nil {
						records = append(records, repositoryRecordFromInfo(info))
					}
				}
			}
			lastKey = displayPath
			if pageSize > 0 && len(repoIDs) >= pageSize {
				pageFull = true
			}
			return nil
		})
	})
	if err != nil {
		s.logger.Error("failed to list repositories", "error", err)
		return nil, fmt.Errorf("failed to list repositories: %w", err)
	}

	next := ""
	if hasMore {
		next = lastKey
	}
	s.logger.Debug("listed repositories", "count", len(repoIDs), "total", total, "prefix", prefix)
	return &pb.ListRepositoriesResponse{
		RepositoryIds: repoIDs,
		Repositories:  records,
		NextPageToken: next,
		Total:         total,
	}, nil
}

// ListGuardianPartitions returns Guardian partition records using the sorted
// repository display-path index. It never scans unrelated repositories.
func (s *Server) ListGuardianPartitions(ctx context.Context, req *pb.ListGuardianPartitionsRequest) (*pb.ListGuardianPartitionsResponse, error) {
	pageSize := normalizeListPageSize(req.GetPageSize(), 1000, 5000)
	lower := []byte("guardian")
	upper := prefixUpperBound(lower)
	includeTotal := req.GetPageToken() == ""
	if token := req.GetPageToken(); token != "" {
		lower = append([]byte(token), 0x00)
	}

	var (
		partitions []*pb.GuardianPartitionRecord
		total      int64
		pageFull   bool
		hasMore    bool
		lastKey    string
	)
	if !includeTotal {
		total = -1
	}
	err := s.db.View(func(tx metastore.Tx) error {
		return tx.ScanRange(bucketRepoLookup, lower, upper, func(key, value []byte) error {
			displayPath := string(key)
			isPartition := strings.HasPrefix(displayPath, "guardian/")
			if !isPartition && !(req.GetIncludeSystem() && displayPath == "guardian-system") {
				return nil
			}
			if includeTotal {
				total++
			}
			if pageFull {
				hasMore = true
				if !includeTotal {
					return metastore.ErrStopIteration
				}
				return nil
			}

			raw, getErr := tx.Get(bucketRepos, value)
			if getErr != nil {
				return nil
			}
			var info repoInfo
			if json.Unmarshal(raw, &info) != nil {
				return nil
			}
			partitions = append(partitions, guardianPartitionRecordFromInfo(info))
			lastKey = displayPath
			if len(partitions) >= pageSize {
				pageFull = true
			}
			return nil
		})
	})
	if err != nil {
		s.logger.Error("failed to list guardian partitions", "error", err)
		return nil, fmt.Errorf("failed to list guardian partitions: %w", err)
	}

	next := ""
	if hasMore {
		next = lastKey
	}
	return &pb.ListGuardianPartitionsResponse{
		Partitions:    partitions,
		NextPageToken: next,
		Total:         total,
	}, nil
}

// GetRepositoryInfo returns metadata for a specific repository.
func (s *Server) GetRepositoryInfo(ctx context.Context, req *pb.GetRepositoryInfoRequest) (*pb.GetRepositoryInfoResponse, error) {
	var repoInfoData repoInfo

	err := s.db.View(func(tx metastore.Tx) error {
		value, err := tx.Get(bucketRepos, []byte(req.StorageId))
		if err != nil {
			return err
		}
		return json.Unmarshal(value, &repoInfoData)
	})

	if err != nil {
		s.logger.Error("failed to get repository info", "storage_id", req.StorageId, "error", err)
		return nil, fmt.Errorf("repository not found: %w", err)
	}

	return &pb.GetRepositoryInfoResponse{
		StorageId:     repoInfoData.StorageID,
		DisplayPath:   repoInfoData.DisplayPath,
		Source:        repoInfoData.RepoURL,
		Ref:           repoInfoData.Branch,
		CommitHash:    repoInfoData.CommitHash,
		CommitTime:    repoInfoData.CommitTime,
		CommitMessage: repoInfoData.CommitMessage,
		GuardianUrl:   repoInfoData.GuardianURL,
	}, nil
}

// GetOnboardingStatus returns onboarding status for all repositories on this node.
func (s *Server) GetOnboardingStatus(ctx context.Context, req *pb.OnboardingStatusRequest) (*pb.OnboardingStatusResponse, error) {
	repositories := make(map[string]bool)

	err := s.db.View(func(tx metastore.Tx) error {
		keys, err := tx.GetKeys(bucketOnboardingStatus)
		if err != nil {
			if err == metastore.ErrBucketNotFound || err == metastore.ErrNotFoundKey {
				return nil
			}
			return err
		}

		for _, key := range keys {
			value, err := tx.Get(bucketOnboardingStatus, key)
			if err != nil {
				continue
			}
			storageID := string(key)
			onboarded := string(value) == "true"
			repositories[storageID] = onboarded
		}

		return nil
	})

	if err != nil {
		s.logger.Error("failed to get onboarding status", "error", err)
		return nil, fmt.Errorf("failed to get onboarding status: %w", err)
	}

	s.logger.Debug("returning onboarding status", "count", len(repositories))
	return &pb.OnboardingStatusResponse{
		Repositories: repositories,
	}, nil
}

// MarkRepositoryOnboarded marks a repository as fully onboarded.
func (s *Server) MarkRepositoryOnboarded(ctx context.Context, req *pb.MarkRepositoryOnboardedRequest) (*pb.MarkRepositoryOnboardedResponse, error) {
	err := s.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketOnboardingStatus, []byte(req.StorageId), []byte("true"), 0)
	})

	if err != nil {
		s.logger.Error("failed to mark repository onboarded",
			"storage_id", req.StorageId,
			"error", err)
		return &pb.MarkRepositoryOnboardedResponse{Success: false}, err
	}

	s.logger.Info("repository marked as onboarded", "storage_id", req.StorageId)
	return &pb.MarkRepositoryOnboardedResponse{Success: true}, nil
}

// NodeID returns the server's node ID.
func (s *Server) NodeID() string {
	return s.nodeID
}

// Close closes the server resources.
func (s *Server) Close() error {
	var closeErr error
	if s.workspaceStore != nil {
		s.workspaceStore.Close()
	}
	if s.kvsStore != nil {
		if err := s.kvsStore.Close(); err != nil {
			closeErr = err
		}
	}
	if s.db != nil {
		if err := s.db.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

// hashPath generates a stable inode number from a path using FNV-1a.
func hashPath(path string) uint64 {
	if path == "" {
		return 1
	}
	h := uint64(14695981039346656037) // FNV offset basis
	for _, c := range []byte(path) {
		h ^= uint64(c)
		h *= 1099511628211 // FNV prime
	}
	return h
}
