package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// UploadOptions configures an Object Lock aware upload of backup artifacts.
type UploadOptions struct {
	Dir             string
	Bucket          string
	Prefix          string
	Region          string
	Endpoint        string
	ObjectLockMode  string // GOVERNANCE|COMPLIANCE (empty disables Object Lock)
	ObjectLockUntil time.Time
}

// UploadFiles puts every manifest/report file under opts.Dir into the bucket.
// When Object Lock is configured the retention headers are set on every
// object, so monthly/audit backups cannot be deleted until the window ends.
func UploadFiles(ctx context.Context, opts UploadOptions) (int, error) {
	if strings.TrimSpace(opts.Dir) == "" || strings.TrimSpace(opts.Bucket) == "" {
		return 0, fmt.Errorf("backup: upload directory and bucket are required")
	}
	mode := strings.ToUpper(strings.TrimSpace(opts.ObjectLockMode))
	if mode != "" && mode != string(types.ObjectLockModeGovernance) && mode != string(types.ObjectLockModeCompliance) {
		return 0, fmt.Errorf("backup: object lock mode must be GOVERNANCE or COMPLIANCE")
	}
	if mode != "" && !opts.ObjectLockUntil.After(time.Now()) {
		return 0, fmt.Errorf("backup: object lock retention must be in the future")
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(opts.Region))
	if err != nil {
		return 0, err
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if strings.TrimSpace(opts.Endpoint) != "" {
			o.BaseEndpoint = aws.String(opts.Endpoint)
			o.UsePathStyle = true
		}
	})
	entries, err := os.ReadDir(opts.Dir)
	if err != nil {
		return 0, err
	}
	uploaded := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(opts.Dir, entry.Name()))
		if err != nil {
			return uploaded, err
		}
		key := filepath.ToSlash(filepath.Join(opts.Prefix, entry.Name()))
		input := &s3.PutObjectInput{
			Bucket: aws.String(opts.Bucket),
			Key:    aws.String(key),
			Body:   strings.NewReader(string(data)),
		}
		if mode != "" {
			input.ObjectLockMode = types.ObjectLockMode(mode)
			input.ObjectLockRetainUntilDate = aws.Time(opts.ObjectLockUntil.UTC())
		}
		if _, err := client.PutObject(ctx, input); err != nil {
			return uploaded, fmt.Errorf("backup: upload %s: %w", key, err)
		}
		uploaded++
	}
	return uploaded, nil
}
