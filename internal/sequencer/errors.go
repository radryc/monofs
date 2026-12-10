package sequencer

import "errors"

var (
	// ErrConflict means a path was modified after the intent's base generation.
	ErrConflict = errors.New("sequencer: path conflict")
	// ErrBaseTooOld means the conflict index no longer tracks the intent's
	// base generation. The client must re-read the head and rebase.
	ErrBaseTooOld = errors.New("sequencer: base generation is too old; rebase required")
	// ErrInvalidBase means BaseGeneration is ahead of the committed head.
	ErrInvalidBase = errors.New("sequencer: base generation is ahead of head")
	// ErrInvalidIntent means the request failed structural validation.
	ErrInvalidIntent = errors.New("sequencer: invalid intent")
	// ErrClosed means the sequencer is shutting down or already closed.
	ErrClosed = errors.New("sequencer: closed")
	// ErrNoWAL means durability was required but no WAL was configured.
	ErrNoWAL = errors.New("sequencer: no WAL configured")
	// ErrNotLeader means the fencing lease is no longer held.
	ErrNotLeader = errors.New("sequencer: not the active writer")
	// ErrDuplicateRequest is retained for callers that want to distinguish a
	// replayed request. Replays return the original result without this error.
	ErrDuplicateRequest = errors.New("sequencer: duplicate request id")
)
