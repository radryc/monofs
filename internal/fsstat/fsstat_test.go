package fsstat

import "testing"

func TestFromUsage(t *testing.T) {
	t.Parallel()

	blocks := LogicalTotalBytes / uint64(BlockSize)

	tests := []struct {
		name       string
		usedBytes  uint64
		totalFiles uint64
		wantFree   uint64
		wantFiles  uint64
	}{
		{name: "empty", usedBytes: 0, totalFiles: 0, wantFree: LogicalTotalBytes, wantFiles: LogicalFreeFiles},
		{name: "one block", usedBytes: uint64(BlockSize), totalFiles: 10, wantFree: LogicalTotalBytes - uint64(BlockSize), wantFiles: 10 + LogicalFreeFiles},
		{name: "one byte", usedBytes: 1, totalFiles: 0, wantFree: LogicalTotalBytes - 1, wantFiles: LogicalFreeFiles},
		{name: "full", usedBytes: LogicalTotalBytes, totalFiles: 1, wantFree: 0, wantFiles: 1 + LogicalFreeFiles},
		{name: "over capacity clamps", usedBytes: LogicalTotalBytes + 100, totalFiles: 0, wantFree: 0, wantFiles: LogicalFreeFiles},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := FromUsage(tt.usedBytes, tt.totalFiles)
			if got.Blocks != blocks {
				t.Fatalf("Blocks = %d, want %d", got.Blocks, blocks)
			}
			if got.Bsize != BlockSize || got.Frsize != BlockSize || got.NameLen != NameLen {
				t.Fatalf("unexpected block sizes: %+v", got)
			}
			if got.Files != tt.wantFiles || got.Ffree != LogicalFreeFiles {
				t.Fatalf("file counts = %d/%d, want %d/%d", got.Files, got.Ffree, tt.wantFiles, LogicalFreeFiles)
			}
			wantBfree := uint64(0)
			if tt.wantFree > 0 {
				wantBfree = (tt.wantFree + uint64(BlockSize) - 1) / uint64(BlockSize)
			}
			if got.Bfree != wantBfree || got.Bavail != wantBfree {
				t.Fatalf("free blocks = %d/%d, want %d", got.Bfree, got.Bavail, wantBfree)
			}
		})
	}
}

func TestCeilDiv(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value, unit, want uint64
	}{
		{0, 4096, 0},
		{1, 4096, 1},
		{4096, 4096, 1},
		{4097, 4096, 2},
	}
	for _, tt := range tests {
		if got := ceilDiv(tt.value, tt.unit); got != tt.want {
			t.Fatalf("ceilDiv(%d, %d) = %d, want %d", tt.value, tt.unit, got, tt.want)
		}
	}
}
