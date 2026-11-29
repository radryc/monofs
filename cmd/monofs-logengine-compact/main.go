// Command monofs-logengine-compact backfills compaction for existing telemetry
// chunks. The server compacts recent windows in the background; use this command
// for older data after enabling time-bucketed storage.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/radryc/monofs/internal/storage/logengine"
	"github.com/radryc/monofs/internal/telemetrycrypto"
)

func main() {
	dir := flag.String("dir", "", "Logengine data directory (required)")
	signalName := flag.String("signal", "all", "Signal to compact: logs, metrics, traces, or all")
	fromRaw := flag.String("from", "", "Start time in RFC3339 (required)")
	toRaw := flag.String("to", "", "End time in RFC3339 (required)")
	window := flag.Duration("window", 0, "Compaction window; 0 uses 1h for logs, 30m for traces, 15m for metrics")
	showStats := flag.Bool("stats", false, "Print compactor and retention counters after the run")
	telemetryEncryption := flag.String("telemetry-encryption", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION")), "Telemetry encryption: off, read, or envelope (default off)")
	telemetryEncryptionMode := flag.String("telemetry-encryption-mode", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_MODE")), "Telemetry encryption read policy: observe or enforce (default observe)")
	telemetryEncryptionKeysFile := flag.String("telemetry-encryption-keys-file", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_KEYS_FILE")), "Path to the telemetry encryption key file")
	telemetryEncryptionKeysJSON := flag.String("telemetry-encryption-keys-json", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_KEYS_JSON")), "Inline telemetry encryption key JSON")
	telemetryEncryptionTenant := flag.String("telemetry-encryption-tenant", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_TENANT")), "Tenant used for telemetry encryption keys (default default)")
	telemetrySearch := flag.String("telemetry-search", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_SEARCH")), "Encrypted candidate search: off or sse (default off)")
	telemetrySearchKey := flag.String("telemetry-search-key", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_SEARCH_KEY")), "Base64 32-byte search key for encrypted candidate search")
	telemetrySearchTenant := flag.String("telemetry-search-tenant", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_SEARCH_TENANT")), "Tenant used for search index keys (default default)")
	telemetrySearchNgram := flag.Int("telemetry-search-ngram", 3, "Character ngram size for encrypted regex search (0 disables)")
	flag.Parse()

	if *dir == "" || *fromRaw == "" || *toRaw == "" {
		fmt.Fprintln(os.Stderr, "--dir, --from, and --to are required")
		flag.Usage()
		os.Exit(2)
	}
	from, err := time.Parse(time.RFC3339, *fromRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --from: %v\n", err)
		os.Exit(2)
	}
	to, err := time.Parse(time.RFC3339, *toRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --to: %v\n", err)
		os.Exit(2)
	}
	if !to.After(from) {
		fmt.Fprintln(os.Stderr, "--to must be after --from")
		os.Exit(2)
	}

	signals, err := selectSignals(*signalName)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	encryptionSetting, err := telemetrycrypto.ParseSetting(*telemetryEncryption)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid telemetry encryption setting: %v\n", err)
		os.Exit(2)
	}
	var encryption *telemetrycrypto.Provider
	if encryptionSetting.Write || encryptionSetting.Read {
		encryptionMode := telemetrycrypto.Mode(strings.ToLower(strings.TrimSpace(*telemetryEncryptionMode)))
		if encryptionMode == "" {
			encryptionMode = telemetrycrypto.ModeObserve
		}
		encryption, err = telemetrycrypto.LoadProvider(telemetrycrypto.Config{
			Enabled:     encryptionSetting.Write,
			DecryptOnly: encryptionSetting.Read && !encryptionSetting.Write,
			Mode:        encryptionMode,
			Tenant:      strings.TrimSpace(*telemetryEncryptionTenant),
			KeysFile:    *telemetryEncryptionKeysFile,
			KeysJSON:    *telemetryEncryptionKeysJSON,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid telemetry encryption configuration: %v\n", err)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "telemetry encryption: write=%t read=%t mode=%s\n",
			encryptionSetting.Write, encryptionSetting.Read, encryption.Mode())
	}

	searchIndexConfig, err := logengine.ParseSearchIndexConfig(*telemetrySearch, *telemetrySearchKey, *telemetrySearchTenant, *telemetrySearchNgram)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid telemetry search configuration: %v\n", err)
		os.Exit(2)
	}

	engine := logengine.New(logengine.NewMockS3Store(*dir), logengine.Config{
		LocalCacheDir: *dir,
		ChunkDuration: 5 * time.Minute,
		Encryption:    encryption,
		SearchIndex:   searchIndexConfig,
	})
	defer engine.Close()

	ctx := context.Background()
	for _, signal := range signals {
		step := *window
		if step <= 0 {
			step = defaultWindow(signal)
		}
		for start := from; start.Before(to); start = start.Add(step) {
			end := start.Add(step)
			if end.After(to) {
				end = to
			}
			result, err := engine.CompactRange(ctx, signal, start, end)
			if err != nil {
				fmt.Fprintf(os.Stderr, "compact %s %s..%s: %v\n", signal, start.Format(time.RFC3339), end.Format(time.RFC3339), err)
				os.Exit(1)
			}
			if result.OutputChunks > 0 || result.DeletedChunks > 0 {
				fmt.Printf("%s %s..%s inputs=%d outputs=%d records=%d deleted=%d\n",
					signal, start.Format(time.RFC3339), end.Format(time.RFC3339),
					result.InputChunks, result.OutputChunks, result.Records, result.DeletedChunks)
			}
		}
	}
	if *showStats {
		stats := engine.CompactionStats()
		fmt.Printf("stats: compaction_runs=%d input_chunks=%d output_chunks=%d deleted_chunks=%d records=%d retention_runs=%d retention_deleted_chunks=%d retention_rewritten_chunks=%d retention_dropped_rows=%d\n",
			stats.Runs, stats.InputChunks, stats.OutputChunks, stats.DeletedChunks, stats.Records,
			stats.RetentionRuns, stats.RetentionDeletedChunks, stats.RetentionRewrittenChunks, stats.RetentionDroppedRows)
		if !stats.LastRetentionRun.IsZero() {
			fmt.Printf("stats: last_retention=%s last_retention_deleted=%d last_retention_rewritten=%d last_retention_dropped_rows=%d\n",
				stats.LastRetentionRun.Format(time.RFC3339),
				stats.LastRetentionDeleted, stats.LastRetentionRewritten, stats.LastRetentionDroppedRows)
		}
	}
}

func selectSignals(name string) ([]logengine.Signal, error) {
	switch name {
	case "logs":
		return []logengine.Signal{logengine.SignalLogs}, nil
	case "metrics":
		return []logengine.Signal{logengine.SignalMetrics}, nil
	case "traces":
		return []logengine.Signal{logengine.SignalTraces}, nil
	case "all":
		return []logengine.Signal{logengine.SignalLogs, logengine.SignalMetrics, logengine.SignalTraces}, nil
	default:
		return nil, fmt.Errorf("unknown signal %q", name)
	}
}

func defaultWindow(signal logengine.Signal) time.Duration {
	switch signal {
	case logengine.SignalMetrics:
		return 15 * time.Minute
	case logengine.SignalTraces:
		return 30 * time.Minute
	default:
		return time.Hour
	}
}
