package fuse

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/nutsdb/nutsdb"
)

// PutKegOperation persists an operation-log entry.
func (odb *OverlayDB) PutKegOperation(op KegOperation) error {
	if op.ID == "" {
		return fmt.Errorf("keg operation id is required")
	}
	return odb.putJSONValue(bucketOverlayKegOps, op.ID, op)
}

// GetKegOperation loads one operation-log entry.
func (odb *OverlayDB) GetKegOperation(id string) (KegOperation, bool, error) {
	var op KegOperation
	found, err := odb.getJSONValue(bucketOverlayKegOps, id, &op)
	return op, found, err
}

// DeleteKegOperation removes one operation-log entry.
func (odb *OverlayDB) DeleteKegOperation(id string) error {
	return odb.deleteBucketKey(bucketOverlayKegOps, id)
}

// ListKegOperations returns all operation-log entries ordered oldest first.
func (odb *OverlayDB) ListKegOperations() ([]KegOperation, error) {
	ops := make([]KegOperation, 0)
	err := odb.db.View(func(tx *nutsdb.Tx) error {
		keys, values, err := tx.GetAll(bucketOverlayKegOps)
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return err
		}
		for i := range keys {
			var op KegOperation
			if unmarshalErr := json.Unmarshal(values[i], &op); unmarshalErr == nil {
				if op.ID == "" {
					op.ID = string(keys[i])
				}
				ops = append(ops, op)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(ops, func(i, j int) bool {
		if ops[i].Timestamp.Equal(ops[j].Timestamp) {
			return ops[i].ID < ops[j].ID
		}
		return ops[i].Timestamp.Before(ops[j].Timestamp)
	})
	return ops, nil
}

// PutKegBranch stores a lightweight branch record.
func (odb *OverlayDB) PutKegBranch(b KegBranchRecord) error {
	if b.Name == "" {
		return fmt.Errorf("keg branch name is required")
	}
	return odb.putJSONValue(bucketOverlayKegBranches, b.Name, b)
}

// GetKegBranch loads a lightweight branch record.
func (odb *OverlayDB) GetKegBranch(name string) (KegBranchRecord, bool, error) {
	var b KegBranchRecord
	found, err := odb.getJSONValue(bucketOverlayKegBranches, name, &b)
	return b, found, err
}

// DeleteKegBranch removes a lightweight branch record.
func (odb *OverlayDB) DeleteKegBranch(name string) error {
	return odb.deleteBucketKey(bucketOverlayKegBranches, name)
}

// ListKegBranches returns all lightweight branch records sorted by name.
func (odb *OverlayDB) ListKegBranches() ([]KegBranchRecord, error) {
	out := make([]KegBranchRecord, 0)
	err := odb.db.View(func(tx *nutsdb.Tx) error {
		keys, values, err := tx.GetAll(bucketOverlayKegBranches)
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return err
		}
		for i := range keys {
			var b KegBranchRecord
			if json.Unmarshal(values[i], &b) == nil {
				if b.Name == "" {
					b.Name = string(keys[i])
				}
				out = append(out, b)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// PutKegShelf stores a shelved delta record.
func (odb *OverlayDB) PutKegShelf(s KegShelfRecord) error {
	if s.ID == "" {
		return fmt.Errorf("keg shelf id is required")
	}
	return odb.putJSONValue(bucketOverlayKegShelves, s.ID, s)
}

// GetKegShelf loads a shelf record.
func (odb *OverlayDB) GetKegShelf(id string) (KegShelfRecord, bool, error) {
	var s KegShelfRecord
	found, err := odb.getJSONValue(bucketOverlayKegShelves, id, &s)
	return s, found, err
}

// DeleteKegShelf removes a shelf record.
func (odb *OverlayDB) DeleteKegShelf(id string) error {
	return odb.deleteBucketKey(bucketOverlayKegShelves, id)
}

// ListKegShelves returns shelves ordered by creation time.
func (odb *OverlayDB) ListKegShelves() ([]KegShelfRecord, error) {
	out := make([]KegShelfRecord, 0)
	err := odb.db.View(func(tx *nutsdb.Tx) error {
		keys, values, err := tx.GetAll(bucketOverlayKegShelves)
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return err
		}
		for i := range keys {
			var s KegShelfRecord
			if json.Unmarshal(values[i], &s) == nil {
				if s.ID == "" {
					s.ID = string(keys[i])
				}
				out = append(out, s)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}
