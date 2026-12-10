package sequencer

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

type noopWAL struct{}

func (noopWAL) AppendBatch(context.Context, []*CommitRecord) error { return nil }
func (noopWAL) Recover(context.Context) ([]Head, error)            { return nil, nil }

func BenchmarkSequencerParallelDisjoint(b *testing.B) {
	seq, err := New(Config{
		WAL:               noopWAL{},
		GroupCommitLinger: 2 * time.Millisecond,
		MaxTrackedPaths:   200_000,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer seq.Close()

	var counter atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := counter.Add(1)
			intent := testIntent(fmt.Sprintf("b%d", i), "repo", "main", fmt.Sprintf("p%d", i), 0)
			if _, err := seq.Push(context.Background(), intent); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.ReportAllocs()
}

func BenchmarkSequencerSingleRepoSerial(b *testing.B) {
	seq, err := New(Config{
		WAL:               noopWAL{},
		GroupCommitLinger: 2 * time.Millisecond,
		MaxTrackedPaths:   200_000,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer seq.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		intent := testIntent(fmt.Sprintf("s%d", i), "repo", "main", fmt.Sprintf("p%d", i), uint64(i))
		if _, err := seq.Push(context.Background(), intent); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
}
