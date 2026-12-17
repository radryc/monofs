package fuse

import "fmt"

// PutKegBranch stores a lightweight branch record.
func (sm *SessionManager) PutKegBranch(b KegBranchRecord) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return fmt.Errorf("no active session")
	}
	return sm.db.PutKegBranch(b)
}

// GetKegBranch loads a lightweight branch record.
func (sm *SessionManager) GetKegBranch(name string) (KegBranchRecord, bool, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return KegBranchRecord{}, false, nil
	}
	return sm.db.GetKegBranch(name)
}

// ListKegBranches returns all lightweight branch records.
func (sm *SessionManager) ListKegBranches() ([]KegBranchRecord, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return nil, nil
	}
	return sm.db.ListKegBranches()
}

// DeleteKegBranch removes a lightweight branch record.
func (sm *SessionManager) DeleteKegBranch(name string) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return fmt.Errorf("no active session")
	}
	return sm.db.DeleteKegBranch(name)
}

// PutKegShelf stores a shelf record.
func (sm *SessionManager) PutKegShelf(s KegShelfRecord) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return fmt.Errorf("no active session")
	}
	return sm.db.PutKegShelf(s)
}

// GetKegShelf loads a shelf record by ID.
func (sm *SessionManager) GetKegShelf(id string) (KegShelfRecord, bool, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return KegShelfRecord{}, false, nil
	}
	return sm.db.GetKegShelf(id)
}

// ListKegShelves returns all shelf records.
func (sm *SessionManager) ListKegShelves() ([]KegShelfRecord, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return nil, nil
	}
	return sm.db.ListKegShelves()
}

// DeleteKegShelf removes a shelf record.
func (sm *SessionManager) DeleteKegShelf(id string) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return fmt.Errorf("no active session")
	}
	return sm.db.DeleteKegShelf(id)
}
