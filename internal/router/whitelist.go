// Package router provides ingestion whitelist management.
package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"google.golang.org/grpc/metadata"
)

const (
	whitelistSharedStatePath   = "/.monofs/ingestion-whitelist.json"
	whitelistSharedRefreshTTL  = 2 * time.Second
	whitelistSharedUpdateTries = 5
)

// whitelistStateEntry is the replicated JSON representation of one entry.
type whitelistStateEntry struct {
	ClientID string `json:"client_id"`
	Label    string `json:"label"`
	AddedAt  int64  `json:"added_at"`
}

// whitelistState is the replicated ingestion-whitelist document. It lives in
// the shared KVS backend so a multi-replica router deployment does not serve
// different whitelist state depending on which replica handled the request.
type whitelistState struct {
	Enabled bool                  `json:"enabled"`
	Clients []whitelistStateEntry `json:"clients"`
}

// whitelistEntry stores a whitelisted client.
type whitelistEntry struct {
	clientID string
	label    string
	addedAt  time.Time
}

// whitelistStore manages the set of clients allowed to ingest data.
type whitelistStore struct {
	mu      sync.RWMutex
	entries map[string]*whitelistEntry // clientID -> entry
	enabled bool
}

func newWhitelistStore() *whitelistStore {
	return &whitelistStore{
		entries: make(map[string]*whitelistEntry),
	}
}

// IsAllowed returns true if the given client ID is permitted to ingest.
// When the whitelist is disabled, all clients are allowed.
func (ws *whitelistStore) IsAllowed(clientID string) bool {
	ws.mu.RLock()
	defer ws.mu.RUnlock()

	if !ws.enabled {
		return true
	}
	_, ok := ws.entries[clientID]
	return ok
}

// Add adds a client to the whitelist.
func (ws *whitelistStore) Add(clientID, label string) {
	ws.mu.Lock()
	defer ws.mu.Unlock()

	ws.entries[clientID] = &whitelistEntry{
		clientID: clientID,
		label:    label,
		addedAt:  time.Now(),
	}
}

// Remove removes a client from the whitelist.
func (ws *whitelistStore) Remove(clientID string) bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()

	if _, ok := ws.entries[clientID]; !ok {
		return false
	}
	delete(ws.entries, clientID)
	return true
}

// SetEnabled enables or disables whitelist enforcement.
func (ws *whitelistStore) SetEnabled(enabled bool) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.enabled = enabled
}

// Enabled returns whether the whitelist is active.
func (ws *whitelistStore) Enabled() bool {
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	return ws.enabled
}

// List returns all whitelisted clients.
func (ws *whitelistStore) List() []*whitelistEntry {
	ws.mu.RLock()
	defer ws.mu.RUnlock()

	out := make([]*whitelistEntry, 0, len(ws.entries))
	for _, e := range ws.entries {
		out = append(out, e)
	}
	return out
}

func (ws *whitelistStore) snapshot() whitelistState {
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	state := whitelistState{
		Enabled: ws.enabled,
		Clients: make([]whitelistStateEntry, 0, len(ws.entries)),
	}
	for _, e := range ws.entries {
		state.Clients = append(state.Clients, whitelistStateEntry{
			ClientID: e.clientID,
			Label:    e.label,
			AddedAt:  e.addedAt.Unix(),
		})
	}
	sort.Slice(state.Clients, func(i, j int) bool {
		return state.Clients[i].ClientID < state.Clients[j].ClientID
	})
	return state
}

func (ws *whitelistStore) replace(state whitelistState) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.enabled = state.Enabled
	ws.entries = make(map[string]*whitelistEntry, len(state.Clients))
	for _, e := range state.Clients {
		if e.ClientID == "" {
			continue
		}
		addedAt := time.Unix(e.AddedAt, 0)
		if e.AddedAt == 0 {
			addedAt = time.Now()
		}
		ws.entries[e.ClientID] = &whitelistEntry{
			clientID: e.ClientID,
			label:    e.Label,
			addedAt:  addedAt,
		}
	}
}

func applyAddWhitelistClient(state *whitelistState, clientID, label string) bool {
	now := time.Now().Unix()
	for i := range state.Clients {
		if state.Clients[i].ClientID == clientID {
			state.Clients[i].Label = label
			state.Clients[i].AddedAt = now
			return true
		}
	}
	state.Clients = append(state.Clients, whitelistStateEntry{
		ClientID: clientID,
		Label:    label,
		AddedAt:  now,
	})
	return true
}

func applyRemoveWhitelistClient(state *whitelistState, clientID string) bool {
	for i := range state.Clients {
		if state.Clients[i].ClientID != clientID {
			continue
		}
		state.Clients = append(state.Clients[:i], state.Clients[i+1:]...)
		return true
	}
	return false
}

func (r *Router) markWhitelistSynced() {
	r.whitelistSyncMu.Lock()
	r.whitelistSyncedAt = time.Now()
	r.whitelistSyncMu.Unlock()
}

// refreshWhitelistFromShared replaces the local cache with the shared KVS
// document. With no KVS backend (single-node/tests) it is a no-op.
func (r *Router) refreshWhitelistFromShared(ctx context.Context) error {
	if r == nil || r.guardianVersionKVS == nil || r.whitelist == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, _, exists, err := r.guardianVersionKVS.readSharedStateFile(callCtx, whitelistSharedStatePath)
	if err != nil {
		return err
	}
	var state whitelistState
	if exists && len(data) > 0 {
		if err := json.Unmarshal(data, &state); err != nil {
			return fmt.Errorf("decode shared ingestion whitelist: %w", err)
		}
	}
	r.whitelist.replace(state)
	r.markWhitelistSynced()
	return nil
}

func (r *Router) refreshWhitelistBestEffort(ctx context.Context) {
	if err := r.refreshWhitelistFromShared(ctx); err != nil && r.logger != nil {
		r.logger.Warn("refresh ingestion whitelist from shared store failed", "error", err)
	}
}

// refreshWhitelistIfStale keeps the hot ingestion path fast while ensuring a
// write made on another replica becomes visible within a couple of seconds.
func (r *Router) refreshWhitelistIfStale(ctx context.Context) {
	if r == nil || r.guardianVersionKVS == nil || r.whitelist == nil {
		return
	}
	r.whitelistSyncMu.Lock()
	if !r.whitelistSyncedAt.IsZero() && time.Since(r.whitelistSyncedAt) < whitelistSharedRefreshTTL {
		r.whitelistSyncMu.Unlock()
		return
	}
	r.whitelistSyncedAt = time.Now()
	r.whitelistSyncMu.Unlock()
	r.refreshWhitelistBestEffort(ctx)
}

// mutateWhitelistState performs a CAS round-trip against the shared document
// and updates the local cache on success. mutate returns whether anything
// changed; false means a no-op such as removing an absent entry.
func (r *Router) mutateWhitelistState(ctx context.Context, mutate func(*whitelistState) bool) (bool, error) {
	if r == nil || r.whitelist == nil {
		return false, fmt.Errorf("whitelist store is not initialized")
	}
	if r.guardianVersionKVS == nil {
		state := r.whitelist.snapshot()
		changed := mutate(&state)
		if changed {
			r.whitelist.replace(state)
		}
		return changed, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; attempt < whitelistSharedUpdateTries; attempt++ {
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		data, versionID, exists, err := r.guardianVersionKVS.readSharedStateFile(readCtx, whitelistSharedStatePath)
		cancel()
		if err != nil {
			return false, err
		}
		var state whitelistState
		if exists && len(data) > 0 {
			if err := json.Unmarshal(data, &state); err != nil {
				return false, fmt.Errorf("decode shared ingestion whitelist: %w", err)
			}
		}
		changed := mutate(&state)
		if !changed {
			r.whitelist.replace(state)
			r.markWhitelistSynced()
			return false, nil
		}
		payload, err := json.Marshal(state)
		if err != nil {
			return false, err
		}
		expected := versionID
		if !exists {
			expected = ""
		}
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = r.guardianVersionKVS.writeSharedStateFile(writeCtx, whitelistSharedStatePath, payload, expected)
		cancel()
		if err != nil {
			if isSharedStateConflict(err) {
				continue
			}
			return false, err
		}
		r.whitelist.replace(state)
		r.markWhitelistSynced()
		return true, nil
	}
	return false, fmt.Errorf("ingestion whitelist update conflict: CAS retries exhausted")
}

// ============================================================================
// gRPC RPC implementations
// ============================================================================

func (r *Router) AddWhitelistedClient(ctx context.Context, req *pb.AddWhitelistedClientRequest) (*pb.AddWhitelistedClientResponse, error) {
	if req.ClientId == "" {
		return &pb.AddWhitelistedClientResponse{
			Success: false,
			Message: "client_id is required",
		}, nil
	}

	if _, err := r.mutateWhitelistState(ctx, func(state *whitelistState) bool {
		return applyAddWhitelistClient(state, req.ClientId, req.Label)
	}); err != nil {
		return &pb.AddWhitelistedClientResponse{
			Success: false,
			Message: fmt.Sprintf("update whitelist: %v", err),
		}, nil
	}
	r.logger.Info("client added to ingestion whitelist",
		"client_id", req.ClientId,
		"label", req.Label)

	return &pb.AddWhitelistedClientResponse{
		Success: true,
		Message: fmt.Sprintf("client %s added to whitelist", req.ClientId),
	}, nil
}

func (r *Router) RemoveWhitelistedClient(ctx context.Context, req *pb.RemoveWhitelistedClientRequest) (*pb.RemoveWhitelistedClientResponse, error) {
	if req.ClientId == "" {
		return &pb.RemoveWhitelistedClientResponse{
			Success: false,
			Message: "client_id is required",
		}, nil
	}

	changed, err := r.mutateWhitelistState(ctx, func(state *whitelistState) bool {
		return applyRemoveWhitelistClient(state, req.ClientId)
	})
	if err != nil {
		return &pb.RemoveWhitelistedClientResponse{
			Success: false,
			Message: fmt.Sprintf("update whitelist: %v", err),
		}, nil
	}
	if !changed {
		return &pb.RemoveWhitelistedClientResponse{
			Success: false,
			Message: fmt.Sprintf("client %s not found in whitelist", req.ClientId),
		}, nil
	}

	r.logger.Info("client removed from ingestion whitelist",
		"client_id", req.ClientId)

	return &pb.RemoveWhitelistedClientResponse{
		Success: true,
		Message: fmt.Sprintf("client %s removed from whitelist", req.ClientId),
	}, nil
}

func (r *Router) ListWhitelistedClients(ctx context.Context, _ *pb.ListWhitelistedClientsRequest) (*pb.ListWhitelistedClientsResponse, error) {
	r.refreshWhitelistBestEffort(ctx)
	entries := r.whitelist.List()
	clients := make([]*pb.WhitelistedClient, len(entries))
	for i, e := range entries {
		clients[i] = &pb.WhitelistedClient{
			ClientId: e.clientID,
			Label:    e.label,
			AddedAt:  e.addedAt.Unix(),
		}
	}
	return &pb.ListWhitelistedClientsResponse{
		Clients:          clients,
		WhitelistEnabled: r.whitelist.Enabled(),
	}, nil
}

func (r *Router) SetWhitelistEnabled(ctx context.Context, req *pb.SetWhitelistEnabledRequest) (*pb.SetWhitelistEnabledResponse, error) {
	if _, err := r.mutateWhitelistState(ctx, func(state *whitelistState) bool {
		state.Enabled = req.Enabled
		return true
	}); err != nil {
		return &pb.SetWhitelistEnabledResponse{
			Success: false,
			Message: fmt.Sprintf("update whitelist: %v", err),
		}, nil
	}

	state := "disabled"
	if req.Enabled {
		state = "enabled"
	}
	r.logger.Info("ingestion whitelist "+state, "enabled", req.Enabled)

	return &pb.SetWhitelistEnabledResponse{
		Success: true,
		Message: fmt.Sprintf("ingestion whitelist %s", state),
	}, nil
}

func (r *Router) GetWhitelistStatus(ctx context.Context, _ *pb.GetWhitelistStatusRequest) (*pb.GetWhitelistStatusResponse, error) {
	r.refreshWhitelistBestEffort(ctx)
	entries := r.whitelist.List()
	clients := make([]*pb.WhitelistedClient, len(entries))
	for i, e := range entries {
		clients[i] = &pb.WhitelistedClient{
			ClientId: e.clientID,
			Label:    e.label,
			AddedAt:  e.addedAt.Unix(),
		}
	}
	return &pb.GetWhitelistStatusResponse{
		Enabled:          r.whitelist.Enabled(),
		WhitelistedCount: int32(len(entries)),
		Clients:          clients,
	}, nil
}

// extractClientID reads the x-client-id from gRPC incoming metadata.
func extractClientID(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get("x-client-id")
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// ============================================================================
// HTTP API handlers for web UI
// ============================================================================

// handleWhitelistAPI handles GET (list), POST (add), DELETE (remove) for whitelist entries.
func (r *Router) handleWhitelistAPI(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch req.Method {
	case http.MethodGet:
		r.refreshWhitelistBestEffort(req.Context())
		entries := r.whitelist.List()
		clients := make([]map[string]interface{}, len(entries))
		for i, e := range entries {
			clients[i] = map[string]interface{}{
				"client_id": e.clientID,
				"label":     e.label,
				"added_at":  e.addedAt.Unix(),
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"enabled": r.whitelist.Enabled(),
			"clients": clients,
		})

	case http.MethodPost:
		var body struct {
			ClientID string `json:"client_id"`
			Label    string `json:"label"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "invalid request body",
			})
			return
		}
		if body.ClientID == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "client_id is required",
			})
			return
		}
		if _, err := r.mutateWhitelistState(req.Context(), func(state *whitelistState) bool {
			return applyAddWhitelistClient(state, body.ClientID, body.Label)
		}); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("update whitelist: %v", err),
			})
			return
		}
		r.logger.Info("client added to whitelist via UI",
			"client_id", body.ClientID,
			"label", body.Label)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("client %s added to whitelist", body.ClientID),
		})

	case http.MethodDelete:
		var body struct {
			ClientID string `json:"client_id"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "invalid request body",
			})
			return
		}
		if body.ClientID == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "client_id is required",
			})
			return
		}
		changed, err := r.mutateWhitelistState(req.Context(), func(state *whitelistState) bool {
			return applyRemoveWhitelistClient(state, body.ClientID)
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("update whitelist: %v", err),
			})
			return
		}
		if !changed {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("client %s not found in whitelist", body.ClientID),
			})
			return
		}
		r.logger.Info("client removed from whitelist via UI",
			"client_id", body.ClientID)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("client %s removed from whitelist", body.ClientID),
		})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleWhitelistToggleAPI enables or disables the whitelist.
func (r *Router) handleWhitelistToggleAPI(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": "invalid request body",
		})
		return
	}

	if _, err := r.mutateWhitelistState(req.Context(), func(state *whitelistState) bool {
		state.Enabled = body.Enabled
		return true
	}); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"message": fmt.Sprintf("update whitelist: %v", err),
		})
		return
	}

	state := "disabled"
	if body.Enabled {
		state = "enabled"
	}
	r.logger.Info("whitelist toggled via UI", "enabled", body.Enabled)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": fmt.Sprintf("ingestion whitelist %s", state),
	})
}
