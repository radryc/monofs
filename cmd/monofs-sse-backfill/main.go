// Command monofs-sse-backfill builds search.sse for existing log chunks.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/radryc/monofs/internal/storage/logengine"
	"github.com/radryc/monofs/internal/telemetrycrypto"
)

func main() {
	dir := flag.String("logengine-dir", "", "Directory containing the doctor logengine chunks")
	limit := flag.Int("limit", 0, "Maximum number of chunks to inspect (0 = all)")
	force := flag.Bool("force", false, "Rebuild segments even when the manifest already records one")

	telemetryEncryption := flag.String("telemetry-encryption", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION")), "Telemetry encryption: off, read, or envelope")
	telemetryEncryptionMode := flag.String("telemetry-encryption-mode", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_MODE")), "Telemetry encryption read policy: observe or enforce")
	telemetryEncryptionKeysFile := flag.String("telemetry-encryption-keys-file", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_KEYS_FILE")), "Path to the telemetry encryption key file")
	telemetryEncryptionKeysJSON := flag.String("telemetry-encryption-keys-json", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_KEYS_JSON")), "Inline telemetry encryption key JSON")
	telemetryEncryptionTenant := flag.String("telemetry-encryption-tenant", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_TENANT")), "Tenant used for telemetry encryption keys")

	telemetrySearch := flag.String("telemetry-search", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_SEARCH")), "Encrypted candidate search: sse")
	telemetrySearchKey := flag.String("telemetry-search-key", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_SEARCH_KEY")), "Base64 32-byte search key")
	telemetrySearchTenant := flag.String("telemetry-search-tenant", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_SEARCH_TENANT")), "Tenant used for search index keys")
	telemetrySearchNgram := flag.Int("telemetry-search-ngram", 3, "Character ngram size for encrypted regex search (0 disables)")
	flag.Parse()

	if strings.TrimSpace(*dir) == "" {
		fmt.Fprintln(os.Stderr, "--logengine-dir is required")
		flag.Usage()
		os.Exit(2)
	}
	if *limit < 0 {
		fmt.Fprintln(os.Stderr, "--limit must be >= 0")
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
	}

	searchConfig, err := logengine.ParseSearchIndexConfig(*telemetrySearch, *telemetrySearchKey, *telemetrySearchTenant, *telemetrySearchNgram)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid telemetry search configuration: %v\n", err)
		os.Exit(2)
	}
	if searchConfig == nil {
		fmt.Fprintln(os.Stderr, "telemetry search must be enabled with --telemetry-search=sse")
		os.Exit(2)
	}

	engine := logengine.New(logengine.NewMockS3Store(*dir), logengine.Config{
		LocalCacheDir: *dir,
		ChunkDuration: 5 * time.Minute,
		Encryption:    encryption,
		SearchIndex:   searchConfig,
	})
	defer engine.Close()

	result, err := engine.BackfillSearchIndex(context.Background(), logengine.SearchBackfillOptions{
		Force: *force,
		Limit: *limit,
	})
	if err != nil {
		log.Printf("search backfill failed: %v", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "search backfill: scanned=%d indexed=%d skipped=%d failed=%d\n",
		result.Scanned, result.Indexed, result.Skipped, result.Failed)
	if result.Failed > 0 {
		os.Exit(1)
	}
}
