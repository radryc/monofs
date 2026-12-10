package router

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"sync/atomic"
	"syscall"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/nativeproto"
)

// NativeGateway serves the framed native protocol from inside the router
// process, reusing the router's authoritative namespace view.
type NativeGateway struct {
	router      *Router
	logger      *slog.Logger
	authToken   string
	nextSession atomic.Uint64
}

type nativeGatewaySession struct {
	id           uint64
	nextHandle   uint64
	pathByObject map[nativeproto.ObjectID]string
	objectByPath map[string]nativeproto.ObjectID
	pathByHandle map[uint64]string

	// Negotiated cache policy (milliseconds).
	entryTTLMS uint32
	attrTTLMS  uint32
	dirTTLMS   uint32
	routeTTLMS uint32

	generation uint64

	// dirCache avoids re-reading a whole directory from every node for each
	// page of a paginated ReadDir. It is only read and written by the
	// connection's serve goroutine.
	dirCache        map[string]nativeDirCacheEntry
	dirCacheEntries int
}

type nativeDirCacheEntry struct {
	generation uint64
	expires    time.Time
	entries    []*pb.DirEntry
}

const (
	// A kernel mount can observe millions of paths. Cap the per-session
	// object/path map; when it fills, drop it and let the deterministic
	// path->object-ID check rebind paths on demand. Modern clients always send
	// the path, so this only forces legacy clients to remount.
	maxSessionPaths   = 1 << 16
	maxSessionHandles = 1 << 16
)

func NewNativeGateway(r *Router, logger *slog.Logger) *NativeGateway {
	if logger == nil {
		logger = slog.Default()
	}
	return &NativeGateway{
		router: r,
		logger: logger.With("component", "native-gateway"),
	}
}

// SetAuthToken configures the shared token required by MountRequest.AuthToken.
// An empty token preserves the legacy behavior for tests and explicitly
// unauthenticated development mounts; production startup rejects an empty
// token when the native listener is enabled.
func (g *NativeGateway) SetAuthToken(token string) {
	g.authToken = token
}

func (g *NativeGateway) mountTokenValid(token string) bool {
	if g.authToken == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(g.authToken)) == 1
}

func (g *NativeGateway) currentGeneration() uint64 {
	return g.router.nativeEffectiveGeneration()
}

func (g *NativeGateway) Serve(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}

		go g.handleConn(conn)
	}
}

func (g *NativeGateway) handleConn(conn net.Conn) {
	defer conn.Close()

	var session *nativeGatewaySession

	for {
		if err := conn.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
			return
		}

		hdr, body, err := nativeproto.ReadFrame(conn)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			g.logger.Debug("native frame read failed", "remote_addr", conn.RemoteAddr(), "error", err)
			return
		}

		replyHdr := nativeproto.Header{
			Opcode:     hdr.Opcode,
			RequestID:  hdr.RequestID,
			SessionID:  hdr.SessionID,
			Status:     nativeproto.StatusOK,
			Generation: g.currentGeneration(),
		}

		replyBody, statusCode, newSessionID, generation := g.dispatchFrame(context.Background(), session, hdr, body)
		replyHdr.Status = statusCode
		replyHdr.Generation = generation
		if newSessionID != 0 {
			replyHdr.SessionID = newSessionID
		}

		if hdr.Opcode == nativeproto.OpcodeMount && statusCode == nativeproto.StatusOK && newSessionID != 0 {
			session = g.newSession(newSessionID)
			if err := g.populateMountSession(session, replyBody); err != nil {
				replyHdr.Status = nativeproto.StatusBackendIO
				replyBody = nil
			}
		}

		if err := nativeproto.WriteFrame(conn, replyHdr, replyBody); err != nil {
			g.logger.Debug("native frame write failed", "remote_addr", conn.RemoteAddr(), "error", err)
			return
		}

		if hdr.Opcode == nativeproto.OpcodeUnmount {
			return
		}
	}
}

func (g *NativeGateway) dispatchFrame(ctx context.Context, session *nativeGatewaySession, hdr nativeproto.Header, body []byte) ([]byte, uint32, uint64, uint64) {
	switch hdr.Opcode {
	case nativeproto.OpcodeHello:
		body, status, generation := g.handleHello(body)
		return body, status, 0, generation
	case nativeproto.OpcodeMount:
		body, status, sessionID, generation := g.handleMount(ctx, body)
		return body, status, sessionID, generation
	case nativeproto.OpcodeUnmount:
		return nil, nativeproto.StatusOK, 0, g.currentGeneration()
	case nativeproto.OpcodeLookup:
		body, status, generation := g.handleLookup(ctx, session, hdr.SessionID, body)
		return body, status, 0, generation
	case nativeproto.OpcodeGetAttr:
		body, status, generation := g.handleGetAttr(ctx, session, hdr.SessionID, body)
		return body, status, 0, generation
	case nativeproto.OpcodeReadDir:
		body, status, generation := g.handleReadDir(ctx, session, hdr.SessionID, body)
		return body, status, 0, generation
	case nativeproto.OpcodeStatFS:
		body, status, generation := g.handleStatFS(ctx, session, hdr.SessionID)
		return body, status, 0, generation
	case nativeproto.OpcodeOpenRead:
		body, status, generation := g.handleOpenRead(ctx, session, hdr.SessionID, body)
		return body, status, 0, generation
	case nativeproto.OpcodeRead:
		body, status, generation := g.handleRead(ctx, session, hdr.SessionID, body)
		return body, status, 0, generation
	case nativeproto.OpcodeClose:
		body, status, generation := g.handleClose(session, hdr.SessionID, body)
		return body, status, 0, generation
	case nativeproto.OpcodePing:
		return nil, nativeproto.StatusOK, 0, g.currentGeneration()
	default:
		return nil, nativeproto.StatusUnsupported, 0, g.currentGeneration()
	}
}

func (g *NativeGateway) handleHello(body []byte) ([]byte, uint32, uint64) {
	req, err := nativeproto.DecodeHelloRequest(body)
	if err != nil {
		return nil, nativeproto.StatusInvalidRequest, g.currentGeneration()
	}
	if req.MinVersion > nativeproto.Version1 || req.MaxVersion < nativeproto.Version1 {
		return nil, nativeproto.StatusUnsupported, g.currentGeneration()
	}

	resp := nativeproto.HelloResponse{
		SelectedVersion: nativeproto.Version1,
		ServerCaps: nativeproto.CapabilityRouteTTLs |
			nativeproto.CapabilityStatFS |
			nativeproto.CapabilityPathFallback,
		MaxFrameBytes: nativeproto.MaxFrameBytes,
		MaxReadBytes:  nativeproto.MaxReadBytes,
	}
	return nativeproto.EncodeHelloResponse(resp), nativeproto.StatusOK, g.currentGeneration()
}

func (g *NativeGateway) handleMount(ctx context.Context, body []byte) ([]byte, uint32, uint64, uint64) {
	req, err := nativeproto.DecodeMountRequest(body)
	if err != nil {
		return nil, nativeproto.StatusInvalidRequest, 0, g.currentGeneration()
	}
	if !g.mountTokenValid(req.AuthToken) {
		return nil, nativeproto.StatusAuth, 0, g.currentGeneration()
	}
	if unknown := req.MountFlags & ^(nativeproto.MountFlagReadOnly |
		nativeproto.MountFlagOverlayWrites |
		nativeproto.MountFlagDebug); unknown != 0 {
		return nil, nativeproto.StatusInvalidRequest, 0, g.currentGeneration()
	}

	info, err := g.router.NativeMountInfo(ctx)
	if err != nil {
		return nil, mapErrorStatus(err), 0, g.currentGeneration()
	}

	resp := nativeproto.MountResponse{
		ClusterVersion:      uint64(info.ClusterVersion),
		NamespaceGeneration: uint64(info.NamespaceGeneration),
		GuardianVisible:     info.GuardianVisible,
		RootObjectID:        pathObjectID(""),
		Root:                attrFromGetAttr(info.Root),
		EntryTTLMS:          durationMS(info.TTLs.EntryTTL),
		AttrTTLMS:           durationMS(info.TTLs.AttrTTL),
		DirTTLMS:            durationMS(info.TTLs.DirTTL),
		RouteTTLMS:          durationMS(info.TTLs.RouteTTL),
	}

	sessionID := g.nextSession.Add(1)
	return nativeproto.EncodeMountResponse(resp), nativeproto.StatusOK, sessionID, uint64(info.NamespaceGeneration)
}

func (g *NativeGateway) handleLookup(ctx context.Context, session *nativeGatewaySession, sessionID uint64, body []byte) ([]byte, uint32, uint64) {
	if !session.valid(sessionID) {
		return nil, nativeproto.StatusStaleNamespace, g.currentGeneration()
	}

	req, err := nativeproto.DecodeLookupRequest(body)
	if err != nil {
		return nil, nativeproto.StatusInvalidRequest, g.currentGeneration()
	}
	if err := nativeproto.ValidateName(req.Name); err != nil {
		return nil, nativeproto.StatusInvalidRequest, g.currentGeneration()
	}

	parentPath, ok := session.resolvePath(req.ParentObjectID, req.ParentPath)
	if !ok {
		return nil, nativeproto.StatusStaleNamespace, g.currentGeneration()
	}

	path := nativeproto.JoinPath(parentPath, req.Name)

	lookup, generation, err := g.router.NativeLookup(ctx, path)
	if err != nil {
		return nil, mapErrorStatus(err), uint64(generation)
	}
	session.generation = uint64(generation)

	resp := nativeproto.LookupResponse{
		Found:      lookup.GetFound(),
		EntryTTLMS: session.entryTTLMS,
	}
	if lookup.GetFound() {
		objectID := session.bindPath(path)
		resp.ObjectID = objectID
		attr, _, attrErr := g.router.NativeGetAttr(ctx, path)
		if attrErr == nil && attr.GetFound() {
			resp.Attr = attrFromGetAttr(attr)
		} else {
			resp.Attr = attrFromLookup(lookup)
		}
	}

	return nativeproto.EncodeLookupResponse(resp), nativeproto.StatusOK, uint64(generation)
}

func (g *NativeGateway) handleGetAttr(ctx context.Context, session *nativeGatewaySession, sessionID uint64, body []byte) ([]byte, uint32, uint64) {
	if !session.valid(sessionID) {
		return nil, nativeproto.StatusStaleNamespace, g.currentGeneration()
	}

	req, err := nativeproto.DecodeGetAttrRequest(body)
	if err != nil {
		return nil, nativeproto.StatusInvalidRequest, g.currentGeneration()
	}

	path, ok := session.resolvePath(req.ObjectID, req.Path)
	if !ok {
		return nil, nativeproto.StatusStaleNamespace, g.currentGeneration()
	}

	attr, generation, err := g.router.NativeGetAttr(ctx, path)
	if err != nil {
		return nil, mapErrorStatus(err), uint64(generation)
	}
	session.generation = uint64(generation)

	resp := nativeproto.GetAttrResponse{
		Found:     attr.GetFound(),
		AttrTTLMS: session.attrTTLMS,
	}
	if attr.GetFound() {
		resp.Attr = attrFromGetAttr(attr)
	}

	return nativeproto.EncodeGetAttrResponse(resp), nativeproto.StatusOK, uint64(generation)
}

func (g *NativeGateway) handleReadDir(ctx context.Context, session *nativeGatewaySession, sessionID uint64, body []byte) ([]byte, uint32, uint64) {
	if !session.valid(sessionID) {
		return nil, nativeproto.StatusStaleNamespace, g.currentGeneration()
	}

	req, err := nativeproto.DecodeReadDirRequest(body)
	if err != nil {
		return nil, nativeproto.StatusInvalidRequest, g.currentGeneration()
	}

	path, ok := session.resolvePath(req.DirObjectID, req.Path)
	if !ok {
		return nil, nativeproto.StatusStaleNamespace, g.currentGeneration()
	}

	entries, generation, err := session.dirEntries(ctx, g.router, path)
	if err != nil {
		return nil, mapErrorStatus(err), uint64(generation)
	}

	start := int(req.Cookie)
	if req.Cookie > uint64(len(entries)) || start < 0 {
		start = len(entries)
	}

	limit := len(entries) - start
	if limit > int(nativeproto.MaxDirEntries) {
		limit = int(nativeproto.MaxDirEntries)
	}
	if req.MaxEntries > 0 && int(req.MaxEntries) < limit {
		limit = int(req.MaxEntries)
	}

	// Bound the encoded body as well: a directory with very long names can
	// exceed the frame limit even when the entry count is small.
	encodedBytes := uint64(0)
	if limit > 0 {
		encodedBytes = 4 + 8 + 1 + 4 // header fields of ReadDirResponse
	}
	consumed := 0
	outEntries := make([]nativeproto.DirEntry, 0, limit)
	for _, entry := range entries[start : start+limit] {
		// Never let a malformed backend name become a path component in the
		// session object map. Fail the page rather than silently skipping an
		// entry: a skipped entry would make the client's position/cookie
		// arithmetic ambiguous across a partial getdents() buffer.
		if err := nativeproto.ValidateName(entry.GetName()); err != nil {
			return nil, nativeproto.StatusBackendIO, uint64(generation)
		}
		entryBytes := uint64(4 + len(entry.GetName()) + 16 + 8 + 4)
		if req.MaxBytes > 0 && encodedBytes+entryBytes > uint64(req.MaxBytes) && len(outEntries) > 0 {
			break
		}
		if encodedBytes+entryBytes > uint64(nativeproto.MaxFrameBytes) {
			if len(outEntries) == 0 {
				return nil, nativeproto.StatusInvalidRequest, uint64(generation)
			}
			break
		}
		encodedBytes += entryBytes
		consumed++
		outEntries = append(outEntries, nativeproto.DirEntry{
			Name:     entry.GetName(),
			ObjectID: session.bindPath(nativeproto.JoinPath(path, entry.GetName())),
			Ino:      entry.GetIno(),
			Mode:     entry.GetMode(),
		})
	}

	nextCookie := uint64(start + consumed)
	resp := nativeproto.ReadDirResponse{
		DirTTLMS:   session.dirTTLMS,
		NextCookie: nextCookie,
		EOF:        nextCookie >= uint64(len(entries)),
		Entries:    outEntries,
	}

	return nativeproto.EncodeReadDirResponse(resp), nativeproto.StatusOK, uint64(generation)
}

func (g *NativeGateway) handleStatFS(ctx context.Context, session *nativeGatewaySession, sessionID uint64) ([]byte, uint32, uint64) {
	if !session.valid(sessionID) {
		return nil, nativeproto.StatusStaleNamespace, g.currentGeneration()
	}

	statfs, err := g.router.NativeStatFS(ctx)
	if err != nil {
		return nil, mapErrorStatus(err), g.currentGeneration()
	}

	resp := nativeproto.StatFSResponse{
		Blocks:  statfs.Blocks,
		Bfree:   statfs.Bfree,
		Bavail:  statfs.Bavail,
		Files:   statfs.Files,
		Ffree:   statfs.Ffree,
		Bsize:   statfs.Bsize,
		Frsize:  statfs.Frsize,
		NameLen: statfs.NameLen,
	}
	return nativeproto.EncodeStatFSResponse(resp), nativeproto.StatusOK, uint64(statfs.NamespaceGeneration)
}

func (g *NativeGateway) handleOpenRead(ctx context.Context, session *nativeGatewaySession, sessionID uint64, body []byte) ([]byte, uint32, uint64) {
	generation := g.currentGeneration()

	if !session.valid(sessionID) {
		return nil, nativeproto.StatusStaleNamespace, generation
	}

	req, err := nativeproto.DecodeOpenReadRequest(body)
	if err != nil {
		return nil, nativeproto.StatusInvalidRequest, generation
	}

	path, ok := session.resolvePath(req.ObjectID, req.Path)
	if !ok {
		return nil, nativeproto.StatusStaleNamespace, generation
	}

	attr, nativeGeneration, err := g.router.NativeGetAttr(ctx, path)
	generation = uint64(nativeGeneration)
	if err != nil {
		return nil, mapErrorStatus(err), generation
	}
	session.generation = generation
	if !attr.GetFound() {
		return nil, nativeproto.StatusNotFound, generation
	}
	if attr.GetMode()&uint32(syscall.S_IFMT) == uint32(syscall.S_IFDIR) {
		return nil, nativeproto.StatusIsDir, generation
	}

	handleID, ok := session.bindHandle(path)
	if !ok {
		return nil, nativeproto.StatusUnavailable, generation
	}
	resp := nativeproto.OpenReadResponse{
		HandleID:   handleID,
		Attr:       attrFromGetAttr(attr),
		RouteTTLMS: session.routeTTLMS,
	}
	return nativeproto.EncodeOpenReadResponse(resp), nativeproto.StatusOK, generation
}

func (g *NativeGateway) handleRead(ctx context.Context, session *nativeGatewaySession, sessionID uint64, body []byte) ([]byte, uint32, uint64) {
	generation := g.currentGeneration()

	if !session.valid(sessionID) {
		return nil, nativeproto.StatusStaleNamespace, generation
	}

	req, err := nativeproto.DecodeReadRequest(body)
	if err != nil {
		return nil, nativeproto.StatusInvalidRequest, generation
	}
	if req.Length > nativeproto.MaxReadBytes || req.Offset > math.MaxInt64 {
		return nil, nativeproto.StatusInvalidRequest, generation
	}

	path, ok := session.pathForHandle(req.HandleID)
	if !ok {
		// Handles do not survive a gateway restart. Accept a non-empty path
		// that this session has already bound (the client re-issues OpenRead
		// before retrying), but never an arbitrary unbound path.
		if req.Path == "" {
			return nil, nativeproto.StatusStaleNamespace, generation
		}
		if _, bound := session.objectByPath[req.Path]; !bound {
			return nil, nativeproto.StatusStaleNamespace, generation
		}
		path = req.Path
	}

	var data []byte
	if req.Length > 0 {
		data, err = g.router.NativeRead(ctx, path, int64(req.Offset), int64(req.Length))
		if err != nil {
			return nil, mapErrorStatus(err), generation
		}
		if uint32(len(data)) > req.Length {
			data = data[:req.Length]
		}
	}

	resp := nativeproto.ReadResponse{
		EOF:  req.Length == 0 || uint32(len(data)) < req.Length,
		Data: data,
	}
	return nativeproto.EncodeReadResponse(resp), nativeproto.StatusOK, generation
}

func (g *NativeGateway) handleClose(session *nativeGatewaySession, sessionID uint64, body []byte) ([]byte, uint32, uint64) {
	if !session.valid(sessionID) {
		return nil, nativeproto.StatusStaleNamespace, g.currentGeneration()
	}

	req, err := nativeproto.DecodeCloseRequest(body)
	if err != nil {
		return nil, nativeproto.StatusInvalidRequest, g.currentGeneration()
	}
	// Close is idempotent: a handle may already be gone after a reconnect.
	session.releaseHandle(req.HandleID)
	return nil, nativeproto.StatusOK, g.currentGeneration()
}

func (g *NativeGateway) newSession(id uint64) *nativeGatewaySession {
	defaults := DefaultNativeTTLConfig()
	return &nativeGatewaySession{
		id:           id,
		pathByObject: make(map[nativeproto.ObjectID]string),
		objectByPath: make(map[string]nativeproto.ObjectID),
		pathByHandle: make(map[uint64]string),

		entryTTLMS: durationMS(defaults.EntryTTL),
		attrTTLMS:  durationMS(defaults.AttrTTL),
		dirTTLMS:   durationMS(defaults.DirTTL),
		routeTTLMS: durationMS(defaults.RouteTTL),

		dirCache: make(map[string]nativeDirCacheEntry),
	}
}

func (g *NativeGateway) populateMountSession(session *nativeGatewaySession, body []byte) error {
	resp, err := nativeproto.DecodeMountResponse(body)
	if err != nil {
		return err
	}
	if resp.EntryTTLMS > 0 {
		session.entryTTLMS = resp.EntryTTLMS
	}
	if resp.AttrTTLMS > 0 {
		session.attrTTLMS = resp.AttrTTLMS
	}
	if resp.DirTTLMS > 0 {
		session.dirTTLMS = resp.DirTTLMS
	}
	if resp.RouteTTLMS > 0 {
		session.routeTTLMS = resp.RouteTTLMS
	}
	session.generation = resp.NamespaceGeneration
	session.pathByObject[resp.RootObjectID] = ""
	session.objectByPath[""] = resp.RootObjectID
	return nil
}

func (s *nativeGatewaySession) valid(sessionID uint64) bool {
	return s != nil && s.id != 0 && s.id == sessionID
}

// resolvePath maps a request's object ID to its current-session path. When the
// object ID is unknown (for example after a gateway restart) and the client
// supplied a path, the path is accepted only if its deterministic object ID
// matches the claimed one. That keeps object IDs meaningful and blocks
// arbitrary path injection by a client that only knows a random ID.
func (s *nativeGatewaySession) resolvePath(objectID nativeproto.ObjectID, path string) (string, bool) {
	if resolved, ok := s.pathByObject[objectID]; ok {
		return resolved, true
	}
	if err := nativeproto.ValidatePath(path); err != nil {
		return "", false
	}
	if objectID != pathObjectID(path) {
		return "", false
	}
	s.bindPath(path)
	return path, true
}

// dirEntries returns a directory listing, reusing a short-lived per-session
// cache so paginated ReadDir does not re-fetch the full namespace listing for
// every page.
func (s *nativeGatewaySession) dirEntries(ctx context.Context, r *Router, path string) ([]*pb.DirEntry, int64, error) {
	if cached, ok := s.dirCache[path]; ok && cached.generation == s.generation && time.Now().Before(cached.expires) {
		return cached.entries, int64(cached.generation), nil
	}

	entries, generation, err := r.NativeReadDir(ctx, path)
	if err != nil {
		return nil, generation, err
	}
	s.generation = uint64(generation)

	// Very large directories are served from the router but are not worth
	// pinning per connection.
	if len(entries) > 65536 {
		return entries, generation, nil
	}
	if old, exists := s.dirCache[path]; exists {
		s.dirCacheEntries -= len(old.entries)
		delete(s.dirCache, path)
	}
	if len(s.dirCache) >= 128 || s.dirCacheEntries+len(entries) > 262144 {
		s.dirCache = make(map[string]nativeDirCacheEntry)
		s.dirCacheEntries = 0
	}
	ttl := time.Duration(s.dirTTLMS) * time.Millisecond
	if ttl <= 0 {
		ttl = DefaultNativeTTLConfig().DirTTL
	}
	s.dirCache[path] = nativeDirCacheEntry{
		generation: uint64(generation),
		expires:    time.Now().Add(ttl),
		entries:    entries,
	}
	s.dirCacheEntries += len(entries)
	return entries, generation, nil
}

func (s *nativeGatewaySession) bindPath(path string) nativeproto.ObjectID {
	if objectID, exists := s.objectByPath[path]; exists {
		return objectID
	}

	if len(s.objectByPath) >= maxSessionPaths {
		/*
		 * Keep gateway memory bounded. The path fallback in resolvePath
		 * rebuilds entries lazily for clients that send paths; a legacy
		 * client that only sends object IDs will see StaleNamespace and must
		 * remount.
		 */
		s.objectByPath = make(map[string]nativeproto.ObjectID)
		s.pathByObject = make(map[nativeproto.ObjectID]string)
	}

	objectID := pathObjectID(path)
	s.objectByPath[path] = objectID
	s.pathByObject[objectID] = path
	return objectID
}

func (s *nativeGatewaySession) bindHandle(path string) (uint64, bool) {
	if len(s.pathByHandle) >= maxSessionHandles {
		return 0, false
	}
	s.nextHandle++
	s.pathByHandle[s.nextHandle] = path
	return s.nextHandle, true
}

func (s *nativeGatewaySession) pathForHandle(handleID uint64) (string, bool) {
	path, ok := s.pathByHandle[handleID]
	return path, ok
}

func (s *nativeGatewaySession) releaseHandle(handleID uint64) {
	delete(s.pathByHandle, handleID)
}

func pathObjectID(path string) nativeproto.ObjectID {
	sum := sha256.Sum256([]byte("monofs-native-path:" + path))
	var id nativeproto.ObjectID
	copy(id[:], sum[:len(id)])
	return id
}

func attrFromLookup(resp *pb.LookupResponse) nativeproto.Attr {
	nlink := uint32(1)
	if resp.GetMode()&uint32(syscall.S_IFMT) == uint32(syscall.S_IFDIR) {
		nlink = 2
	}
	return nativeproto.Attr{
		Ino:   resp.GetIno(),
		Mode:  resp.GetMode(),
		Size:  resp.GetSize(),
		Mtime: resp.GetMtime(),
		Atime: resp.GetMtime(),
		Ctime: resp.GetMtime(),
		Nlink: nlink,
	}
}

func attrFromGetAttr(resp *pb.GetAttrResponse) nativeproto.Attr {
	return nativeproto.Attr{
		Ino:   resp.GetIno(),
		Mode:  resp.GetMode(),
		Size:  resp.GetSize(),
		Mtime: resp.GetMtime(),
		Atime: resp.GetAtime(),
		Ctime: resp.GetCtime(),
		Nlink: resp.GetNlink(),
		UID:   resp.GetUid(),
		GID:   resp.GetGid(),
	}
}

func durationMS(d time.Duration) uint32 {
	return uint32(d / time.Millisecond)
}

func mapErrorStatus(err error) uint32 {
	if err == nil {
		return nativeproto.StatusOK
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nativeproto.StatusCancelled
	default:
		return nativeproto.StatusUnavailable
	}
}
