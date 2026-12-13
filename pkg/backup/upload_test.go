package backup

import (
	"context"
	"testing"
	"time"
)

func TestUploadRejectsInvalidOptions(t *testing.T) {
	ctx := context.Background()
	if _, err := UploadFiles(ctx, UploadOptions{}); err == nil {
		t.Fatal("empty options accepted")
	}
	if _, err := UploadFiles(ctx, UploadOptions{
		Dir: t.TempDir(), Bucket: "b", ObjectLockMode: "nonsense",
		ObjectLockUntil: time.Now().Add(time.Hour),
	}); err == nil {
		t.Fatal("invalid object lock mode accepted")
	}
	if _, err := UploadFiles(ctx, UploadOptions{
		Dir: t.TempDir(), Bucket: "b", ObjectLockMode: "GOVERNANCE",
		ObjectLockUntil: time.Now().Add(-time.Hour),
	}); err == nil {
		t.Fatal("past object lock retention accepted")
	}
}
