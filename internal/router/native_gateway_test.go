package router

import (
	"context"
	"log/slog"
	"net"
	"syscall"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/fsstat"
	"github.com/radryc/monofs/internal/nativeproto"
)

func TestNativeGatewayMountRequiresToken(t *testing.T) {
	gateway := NewNativeGateway(nil, slog.Default())
	gateway.SetAuthToken("expected-token")

	if gateway.mountTokenValid("wrong-token") {
		t.Fatal("wrong token accepted")
	}
	if !gateway.mountTokenValid("expected-token") {
		t.Fatal("expected token rejected")
	}
}

func TestNativeGatewayHelloMountLookupReadDirAndStatFS(t *testing.T) {
	client, cleanup := newNativeNamespaceTestClient(t, &nativeNamespaceTestNodeServer{
		lookup: map[string]*pb.LookupResponse{
			"github.com": {
				Found: true,
				Ino:   10,
				Mode:  0o755 | uint32(syscall.S_IFDIR),
			},
		},
		attr: map[string]*pb.GetAttrResponse{
			"github.com": {
				Found: true,
				Ino:   10,
				Mode:  0o755 | uint32(syscall.S_IFDIR),
				Nlink: 2,
			},
		},
		readdir: map[string][]*pb.DirEntry{
			"": {
				{Name: "github.com", Mode: 0o755 | uint32(syscall.S_IFDIR), Ino: 10},
			},
		},
	})
	defer cleanup()

	router := NewRouter(DefaultRouterConfig(), nil)
	defer router.Close()
	router.nodes["node-1"] = &nodeState{
		info: &pb.NodeInfo{
			NodeId:         "node-1",
			Address:        "bufnet",
			Healthy:        true,
			Weight:         1,
			DiskUsedBytes:  int64(4 * nativeNamespaceBlockSize),
			DiskTotalBytes: int64(8 * nativeNamespaceBlockSize),
			DiskFreeBytes:  int64(4 * nativeNamespaceBlockSize),
			TotalFiles:     1,
		},
		client: client,
		status: NodeActive,
	}

	gateway := NewNativeGateway(router, slog.Default())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	defer listener.Close()

	errCh := make(chan error, 1)
	go func() {
		errCh <- gateway.Serve(listener)
	}()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial() error = %v", err)
	}
	defer conn.Close()

	helloReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeHello,
		RequestID: 1,
	}, nativeproto.EncodeHelloRequest(nativeproto.HelloRequest{
		MinVersion: nativeproto.Version1,
		MaxVersion: nativeproto.Version1,
		ClientKind: "conformance",
	}))
	if helloReply.Status != nativeproto.StatusOK {
		t.Fatalf("hello status = %d", helloReply.Status)
	}

	mountReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeMount,
		RequestID: 2,
	}, nativeproto.EncodeMountRequest(nativeproto.MountRequest{
		ClientID:   "native-test",
		Hostname:   "localhost",
		MountFlags: nativeproto.MountFlagReadOnly | nativeproto.MountFlagOverlayWrites,
	}))
	if mountReply.Status != nativeproto.StatusOK {
		t.Fatalf("mount status = %d", mountReply.Status)
	}

	mountResp, err := nativeproto.DecodeMountResponse(mountReply.Body)
	if err != nil {
		t.Fatalf("DecodeMountResponse() error = %v", err)
	}
	if mountReply.SessionID == 0 {
		t.Fatal("expected non-zero session id in mount reply header")
	}
	if got, want := mountResp.NamespaceGeneration, router.nativeEffectiveGeneration(); got != want {
		t.Fatalf("mount namespace generation = %d, want %d", got, want)
	}

	readdirReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeReadDir,
		RequestID: 3,
		SessionID: mountReply.SessionID,
	}, nativeproto.EncodeReadDirRequest(nativeproto.ReadDirRequest{
		DirObjectID: mountResp.RootObjectID,
		MaxEntries:  16,
	}))
	if readdirReply.Status != nativeproto.StatusOK {
		t.Fatalf("readdir status = %d", readdirReply.Status)
	}
	readdirResp, err := nativeproto.DecodeReadDirResponse(readdirReply.Body)
	if err != nil {
		t.Fatalf("DecodeReadDirResponse() error = %v", err)
	}
	if len(readdirResp.Entries) != 1 || readdirResp.Entries[0].Name != "github.com" {
		t.Fatalf("readdir entries = %+v", readdirResp.Entries)
	}

	lookupReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeLookup,
		RequestID: 4,
		SessionID: mountReply.SessionID,
	}, nativeproto.EncodeLookupRequest(nativeproto.LookupRequest{
		ParentObjectID: mountResp.RootObjectID,
		Name:           "github.com",
	}))
	if lookupReply.Status != nativeproto.StatusOK {
		t.Fatalf("lookup status = %d", lookupReply.Status)
	}
	lookupResp, err := nativeproto.DecodeLookupResponse(lookupReply.Body)
	if err != nil {
		t.Fatalf("DecodeLookupResponse() error = %v", err)
	}
	if !lookupResp.Found || lookupResp.Attr.Ino != 10 {
		t.Fatalf("lookup response = %+v", lookupResp)
	}

	getattrReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeGetAttr,
		RequestID: 5,
		SessionID: mountReply.SessionID,
	}, nativeproto.EncodeGetAttrRequest(nativeproto.GetAttrRequest{
		ObjectID: lookupResp.ObjectID,
	}))
	if getattrReply.Status != nativeproto.StatusOK {
		t.Fatalf("getattr status = %d", getattrReply.Status)
	}

	statfsReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeStatFS,
		RequestID: 6,
		SessionID: mountReply.SessionID,
	}, nil)
	if statfsReply.Status != nativeproto.StatusOK {
		t.Fatalf("statfs status = %d", statfsReply.Status)
	}
	statfsResp, err := nativeproto.DecodeStatFSResponse(statfsReply.Body)
	if err != nil {
		t.Fatalf("DecodeStatFSResponse() error = %v", err)
	}
	want := fsstat.FromUsage(uint64(4*nativeNamespaceBlockSize), 1)
	if statfsResp.Blocks != want.Blocks {
		t.Fatalf("statfs blocks = %d, want %d", statfsResp.Blocks, want.Blocks)
	}
	if statfsResp.Bfree != want.Bfree {
		t.Fatalf("statfs bfree = %d, want %d", statfsResp.Bfree, want.Bfree)
	}

	router.bumpNativeNamespaceGeneration("test")
	pingReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodePing,
		RequestID: 7,
		SessionID: mountReply.SessionID,
	}, nil)
	if pingReply.Status != nativeproto.StatusOK {
		t.Fatalf("ping status = %d", pingReply.Status)
	}
	if got, want := pingReply.Generation, router.nativeEffectiveGeneration(); got != want {
		t.Fatalf("ping generation = %d, want %d", got, want)
	}

	_ = listener.Close()
	if err := <-errCh; err != nil {
		t.Fatalf("gateway serve error = %v", err)
	}
}

func TestNativeGatewayOpenReadReadAndClose(t *testing.T) {
	client, cleanup := newNativeNamespaceTestClient(t, &nativeNamespaceTestNodeServer{
		lookup: map[string]*pb.LookupResponse{
			"README.md": {
				Found: true,
				Ino:   42,
				Mode:  0o644 | uint32(syscall.S_IFREG),
				Size:  11,
			},
		},
		attr: map[string]*pb.GetAttrResponse{
			"README.md": {
				Found: true,
				Ino:   42,
				Mode:  0o644 | uint32(syscall.S_IFREG),
				Size:  11,
				Nlink: 1,
			},
		},
		readdir: map[string][]*pb.DirEntry{
			"": {
				{Name: "README.md", Mode: 0o644 | uint32(syscall.S_IFREG), Ino: 42},
			},
		},
		read: map[string][]byte{
			"README.md": []byte("hello world"),
		},
	})
	defer cleanup()

	router := NewRouter(DefaultRouterConfig(), nil)
	defer router.Close()
	router.nodes["node-1"] = &nodeState{
		info: &pb.NodeInfo{
			NodeId:         "node-1",
			Address:        "bufnet",
			Healthy:        true,
			Weight:         1,
			DiskUsedBytes:  int64(4 * nativeNamespaceBlockSize),
			DiskTotalBytes: int64(8 * nativeNamespaceBlockSize),
			DiskFreeBytes:  int64(4 * nativeNamespaceBlockSize),
			TotalFiles:     1,
		},
		client: client,
		status: NodeActive,
	}

	gateway := NewNativeGateway(router, slog.Default())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	defer listener.Close()

	errCh := make(chan error, 1)
	go func() {
		errCh <- gateway.Serve(listener)
	}()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial() error = %v", err)
	}
	defer conn.Close()

	_ = roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeHello,
		RequestID: 1,
	}, nativeproto.EncodeHelloRequest(nativeproto.HelloRequest{
		MinVersion: nativeproto.Version1,
		MaxVersion: nativeproto.Version1,
		ClientKind: "conformance",
	}))

	mountReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeMount,
		RequestID: 2,
	}, nativeproto.EncodeMountRequest(nativeproto.MountRequest{
		ClientID:   "native-test",
		Hostname:   "localhost",
		MountFlags: nativeproto.MountFlagReadOnly,
	}))
	mountResp, err := nativeproto.DecodeMountResponse(mountReply.Body)
	if err != nil {
		t.Fatalf("DecodeMountResponse() error = %v", err)
	}

	lookupReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeLookup,
		RequestID: 3,
		SessionID: mountReply.SessionID,
	}, nativeproto.EncodeLookupRequest(nativeproto.LookupRequest{
		ParentObjectID: mountResp.RootObjectID,
		Name:           "README.md",
	}))
	if lookupReply.Status != nativeproto.StatusOK {
		t.Fatalf("lookup status = %d", lookupReply.Status)
	}
	lookupResp, err := nativeproto.DecodeLookupResponse(lookupReply.Body)
	if err != nil {
		t.Fatalf("DecodeLookupResponse() error = %v", err)
	}

	openReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeOpenRead,
		RequestID: 4,
		SessionID: mountReply.SessionID,
	}, nativeproto.EncodeOpenReadRequest(nativeproto.OpenReadRequest{
		ObjectID: lookupResp.ObjectID,
	}))
	if openReply.Status != nativeproto.StatusOK {
		t.Fatalf("open status = %d", openReply.Status)
	}
	openResp, err := nativeproto.DecodeOpenReadResponse(openReply.Body)
	if err != nil {
		t.Fatalf("DecodeOpenReadResponse() error = %v", err)
	}

	readReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeRead,
		RequestID: 5,
		SessionID: mountReply.SessionID,
	}, nativeproto.EncodeReadRequest(nativeproto.ReadRequest{
		HandleID: openResp.HandleID,
		Offset:   0,
		Length:   5,
	}))
	if readReply.Status != nativeproto.StatusOK {
		t.Fatalf("read status = %d", readReply.Status)
	}
	readResp, err := nativeproto.DecodeReadResponse(readReply.Body)
	if err != nil {
		t.Fatalf("DecodeReadResponse() error = %v", err)
	}
	if string(readResp.Data) != "hello" || readResp.EOF {
		t.Fatalf("read response = %+v", readResp)
	}

	closeReply := roundTripNativeFrame(t, conn, nativeproto.Header{
		Opcode:    nativeproto.OpcodeClose,
		RequestID: 6,
		SessionID: mountReply.SessionID,
	}, nativeproto.EncodeCloseRequest(nativeproto.CloseRequest{
		HandleID: openResp.HandleID,
	}))
	if closeReply.Status != nativeproto.StatusOK {
		t.Fatalf("close status = %d", closeReply.Status)
	}

	_ = listener.Close()
	if err := <-errCh; err != nil {
		t.Fatalf("gateway serve error = %v", err)
	}
}

func TestNativeGatewayRejectsDotNames(t *testing.T) {
	gw, _, session, cleanup := newTierANativeGateway(t)
	defer cleanup()

	hdr := nativeproto.Header{Opcode: nativeproto.OpcodeLookup, SessionID: session.id}
	for _, name := range []string{"", ".", "..", "a/b", "bad\x00name"} {
		_, status, _, _ := gw.dispatchFrame(context.Background(), session, hdr,
			nativeproto.EncodeLookupRequest(nativeproto.LookupRequest{
				ParentObjectID: pathObjectID(""),
				Name:           name,
			}))
		if status != nativeproto.StatusInvalidRequest {
			t.Fatalf("lookup name %q status = %d, want InvalidRequest", name, status)
		}
	}
}

func TestNativeGatewayEnforcesReadLimit(t *testing.T) {
	gw, _, session, cleanup := newTierANativeGateway(t)
	defer cleanup()

	hdr := nativeproto.Header{Opcode: nativeproto.OpcodeRead, SessionID: session.id}
	_, status, _, _ := gw.dispatchFrame(context.Background(), session, hdr,
		nativeproto.EncodeReadRequest(nativeproto.ReadRequest{
			HandleID: 1,
			Length:   nativeproto.MaxReadBytes + 1,
		}))
	if status != nativeproto.StatusInvalidRequest {
		t.Fatalf("oversized read status = %d, want InvalidRequest", status)
	}
}

func TestNativeGatewayPathFallbackRebindsAfterReconnect(t *testing.T) {
	gw, node, _, cleanup := newTierANativeGateway(t)
	defer cleanup()

	filePath := "github.com/acme/repo/file.txt"
	node.attrs[filePath] = &pb.GetAttrResponse{
		Found: true, Ino: 11, Mode: 0o644, Size: 5, Nlink: 1,
	}

	// A fresh session emulates the gateway restarting: no object IDs are
	// bound yet, so the client must be able to recover using the path.
	session := gw.newSession(42)
	if err := gw.populateMountSession(session, nativeproto.EncodeMountResponse(nativeproto.MountResponse{
		RootObjectID: pathObjectID(""),
	})); err != nil {
		t.Fatalf("populate mount session: %v", err)
	}

	hdr := nativeproto.Header{Opcode: nativeproto.OpcodeGetAttr, SessionID: session.id}
	body, status, _, _ := gw.dispatchFrame(context.Background(), session, hdr,
		nativeproto.EncodeGetAttrRequest(nativeproto.GetAttrRequest{
			ObjectID: pathObjectID(filePath),
			Path:     filePath,
		}))
	if status != nativeproto.StatusOK {
		t.Fatalf("getattr fallback status = %d", status)
	}
	resp, err := nativeproto.DecodeGetAttrResponse(body)
	if err != nil || !resp.Found || resp.Attr.Size != 5 {
		t.Fatalf("getattr fallback resp = %+v err=%v", resp, err)
	}

	// The path must match the claimed object ID; arbitrary path injection is
	// rejected even though the object ID itself is deterministic.
	_, status, _, _ = gw.dispatchFrame(context.Background(), session,
		nativeproto.Header{Opcode: nativeproto.OpcodeGetAttr, SessionID: session.id},
		nativeproto.EncodeGetAttrRequest(nativeproto.GetAttrRequest{
			ObjectID: pathObjectID("some/other/file"),
			Path:     filePath,
		}))
	if status != nativeproto.StatusStaleNamespace {
		t.Fatalf("mismatched path status = %d, want StaleNamespace", status)
	}
}

func TestNativeGatewayReadDirHonorsMaxBytes(t *testing.T) {
	gw, node, session, cleanup := newTierANativeGateway(t)
	defer cleanup()

	dirPath := "dir"
	node.dirEntries[dirPath] = []*pb.DirEntry{
		{Name: "a", Ino: 1},
		{Name: "b", Ino: 2},
	}
	dirID := session.bindPath(dirPath)
	hdr := nativeproto.Header{Opcode: nativeproto.OpcodeReadDir, SessionID: session.id}
	body, status, _, _ := gw.dispatchFrame(context.Background(), session, hdr,
		nativeproto.EncodeReadDirRequest(nativeproto.ReadDirRequest{
			DirObjectID: dirID,
			MaxBytes:    60,
		}))
	if status != nativeproto.StatusOK {
		t.Fatalf("readdir status = %d", status)
	}
	resp, err := nativeproto.DecodeReadDirResponse(body)
	if err != nil {
		t.Fatalf("DecodeReadDirResponse: %v", err)
	}
	if len(resp.Entries) != 1 || resp.EOF {
		t.Fatalf("max-bytes readdir = %+v", resp)
	}
}

type nativeReply struct {
	nativeproto.Header
	Body []byte
}

func roundTripNativeFrame(t *testing.T, conn net.Conn, hdr nativeproto.Header, body []byte) nativeReply {
	t.Helper()

	if err := nativeproto.WriteFrame(conn, hdr, body); err != nil {
		t.Fatalf("WriteFrame() error = %v", err)
	}
	replyHdr, replyBody, err := nativeproto.ReadFrame(conn)
	if err != nil {
		t.Fatalf("ReadFrame() error = %v", err)
	}
	return nativeReply{
		Header: replyHdr,
		Body:   replyBody,
	}
}
