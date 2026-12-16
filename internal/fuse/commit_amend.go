package fuse

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// AmendLocalCommit updates the latest unpushed local virtual commit on the
// current logical branch. If staged entries exist they are folded into that
// commit; otherwise only message/author fields are updated.
func (cm *CommitManager) AmendLocalCommit(ctx context.Context, opts CommitOptions) (*CommitResult, error) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	session := cm.sessionMgr.GetCurrentSession()
	if session == nil {
		return nil, fmt.Errorf("no active session")
	}

	logicalBranch, foundBranch, err := cm.sessionMgr.GetCurrentLogicalBranch()
	if err != nil {
		return nil, fmt.Errorf("read current logical branch: %w", err)
	}
	if !foundBranch {
		logicalBranch = ""
	}
	allCommits, err := cm.sessionMgr.ListLocalVirtualCommits()
	if err != nil {
		return nil, fmt.Errorf("list local commits: %w", err)
	}
	sortLocalVirtualCommits(allCommits)
	var target *LocalVirtualCommit
	for i := len(allCommits) - 1; i >= 0; i-- {
		c := allCommits[i]
		if c.Pushed {
			continue
		}
		if strings.TrimSpace(c.LogicalBranch) != strings.TrimSpace(logicalBranch) {
			continue
		}
		target = &allCommits[i]
		break
	}
	if target == nil {
		return nil, fmt.Errorf("no unpushed local commit to amend on the current branch")
	}
	if target.Pushed {
		return nil, fmt.Errorf("cannot amend commit %s: it has already been pushed", target.ID)
	}

	stagedEntries, err := cm.sessionMgr.ListStagedEntries()
	if err != nil {
		return nil, fmt.Errorf("list staged entries: %w", err)
	}
	scope := strings.Trim(strings.TrimSpace(opts.PathPrefix), "/")
	if scope != "" {
		filtered := stagedEntries[:0]
		for _, entry := range stagedEntries {
			if requestedPathMatchesChange(scope, entry.Path) {
				filtered = append(filtered, entry)
			}
		}
		stagedEntries = filtered
	}

	result := &CommitResult{
		Success:       true,
		Errors:        make(map[string]string),
		SessionID:     session.ID,
		LocalCommitID: target.ID,
	}
	processed := 0

	if len(stagedEntries) > 0 {
		// Build repository operations for the new staged entries using the
		// existing helper (it creates a scratch commit object we only use for
		// repository/operation grouping and metadata).
		scratch, scratchProcessed, err := cm.buildLocalVirtualCommit(ctx, stagedEntries, opts)
		if err != nil {
			return nil, err
		}
		processed = scratchProcessed
		mergeCommitRepositories(target, scratch.Repositories)
		if opts.LogicalCommitMessage != "" {
			target.Message = strings.TrimSpace(opts.LogicalCommitMessage)
		}
		if strings.TrimSpace(opts.AuthorName) != "" {
			target.AuthorName = strings.TrimSpace(opts.AuthorName)
		}
		if strings.TrimSpace(opts.AuthorEmail) != "" {
			target.AuthorEmail = strings.TrimSpace(opts.AuthorEmail)
		}
		if err := cm.sessionMgr.PutLocalVirtualCommit(*target); err != nil {
			return nil, fmt.Errorf("persist amended commit: %w", err)
		}
		if err := cm.advanceOverlayBaseline(stagedEntries); err != nil {
			return nil, err
		}
		if scope != "" {
			for _, entry := range stagedEntries {
				if err := cm.sessionMgr.DeleteStagedEntry(entry.Path); err != nil {
					return nil, fmt.Errorf("clear staged entry %s: %w", entry.Path, err)
				}
			}
		} else if err := cm.sessionMgr.ClearStagedEntries(); err != nil {
			return nil, fmt.Errorf("clear staged entries: %w", err)
		}
	} else {
		if strings.TrimSpace(opts.LogicalCommitMessage) == "" && strings.TrimSpace(opts.AuthorName) == "" && strings.TrimSpace(opts.AuthorEmail) == "" {
			return nil, fmt.Errorf("nothing to amend: pass --message/--author or stage changes first")
		}
		if opts.LogicalCommitMessage != "" {
			target.Message = strings.TrimSpace(opts.LogicalCommitMessage)
		}
		if strings.TrimSpace(opts.AuthorName) != "" {
			target.AuthorName = strings.TrimSpace(opts.AuthorName)
		}
		if strings.TrimSpace(opts.AuthorEmail) != "" {
			target.AuthorEmail = strings.TrimSpace(opts.AuthorEmail)
		}
		if err := cm.sessionMgr.PutLocalVirtualCommit(*target); err != nil {
			return nil, fmt.Errorf("persist amended commit: %w", err)
		}
	}

	result.FilesProcessed = processed
	result.Repositories = len(target.Repositories)
	result.Message = fmt.Sprintf("amended local commit %s", target.ID)
	return result, nil
}

// mergeCommitRepositories folds new repository operations into an existing
// commit, replacing operations for paths that changed.
func mergeCommitRepositories(target *LocalVirtualCommit, incoming []LocalCommitRepository) {
	for _, inRepo := range incoming {
		var dest *LocalCommitRepository
		for i := range target.Repositories {
			if strings.TrimSpace(target.Repositories[i].DisplayPath) == strings.TrimSpace(inRepo.DisplayPath) &&
				strings.TrimSpace(target.Repositories[i].StorageID) == strings.TrimSpace(inRepo.StorageID) {
				dest = &target.Repositories[i]
				break
			}
		}
		if dest == nil {
			target.Repositories = append(target.Repositories, inRepo)
			continue
		}
		for _, inOp := range inRepo.Operations {
			replaced := false
			for i := range dest.Operations {
				if dest.Operations[i].Path == inOp.Path {
					dest.Operations[i] = inOp
					replaced = true
					break
				}
			}
			if !replaced {
				dest.Operations = append(dest.Operations, inOp)
			}
		}
		sort.Slice(dest.Operations, func(i, j int) bool {
			if dest.Operations[i].Path != dest.Operations[j].Path {
				return dest.Operations[i].Path < dest.Operations[j].Path
			}
			return dest.Operations[i].Kind < dest.Operations[j].Kind
		})
	}
	sort.Slice(target.Repositories, func(i, j int) bool {
		return target.Repositories[i].DisplayPath < target.Repositories[j].DisplayPath
	})
}
