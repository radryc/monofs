package nativeproto

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestLookupRequestPathRoundTrip(t *testing.T) {
	want := LookupRequest{
		ParentObjectID: ObjectID{1, 2, 3},
		Name:           "file.txt",
		ParentPath:     "repo/dir",
	}
	got, err := DecodeLookupRequest(EncodeLookupRequest(want))
	if err != nil {
		t.Fatalf("DecodeLookupRequest: %v", err)
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDecodeLookupRequestWithoutPath(t *testing.T) {
	// A version-1 frame from a client that predates the path fallback field.
	var enc encoder
	enc.objectID(ObjectID{9})
	enc.str("old-client")

	got, err := DecodeLookupRequest(enc.Bytes())
	if err != nil {
		t.Fatalf("DecodeLookupRequest: %v", err)
	}
	if got.Name != "old-client" || got.ParentPath != "" {
		t.Fatalf("got %+v", got)
	}
}

func TestFrameHeaderWireFormat(t *testing.T) {
	var buf bytes.Buffer
	hdr := Header{
		Opcode:     OpcodeRead,
		RequestID:  0x0102030405060708,
		SessionID:  0x1112131415161718,
		Generation: 0x2122232425262728,
	}
	if err := WriteFrame(&buf, hdr, nil); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	raw := buf.Bytes()
	if len(raw) != HeaderSize {
		t.Fatalf("frame length = %d, want %d", len(raw), HeaderSize)
	}
	if got := binary.LittleEndian.Uint32(raw[0:4]); got != FrameMagic {
		t.Fatalf("magic = %#x", got)
	}
	if got := binary.LittleEndian.Uint16(raw[4:6]); got != Version1 {
		t.Fatalf("version = %d", got)
	}
	if got := binary.LittleEndian.Uint16(raw[6:8]); got != OpcodeRead {
		t.Fatalf("opcode = %#x", got)
	}
	if got := binary.LittleEndian.Uint32(raw[12:16]); got != HeaderSize {
		t.Fatalf("header_len = %d", got)
	}
	if got := binary.LittleEndian.Uint64(raw[20:28]); got != hdr.RequestID {
		t.Fatalf("request_id = %#x", got)
	}
	if got := binary.LittleEndian.Uint64(raw[28:36]); got != hdr.SessionID {
		t.Fatalf("session_id = %#x", got)
	}
	if got := binary.LittleEndian.Uint64(raw[44:52]); got != hdr.Generation {
		t.Fatalf("generation = %#x", got)
	}
}

func TestLookupRequestWireFormat(t *testing.T) {
	var objectID ObjectID
	for i := range objectID {
		objectID[i] = byte(i)
	}
	got := EncodeLookupRequest(LookupRequest{
		ParentObjectID: objectID,
		Name:           "a",
		ParentPath:     "b",
	})
	want := append([]byte{}, objectID[:]...)
	want = append(want, 1, 0, 0, 0, 'a', 1, 0, 0, 0, 'b')
	if !bytes.Equal(got, want) {
		t.Fatalf("wire format = %x, want %x", got, want)
	}
}

func TestNamespaceValidation(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b", "a\x00b"} {
		if err := ValidateName(name); err == nil {
			t.Errorf("ValidateName(%q) = nil, want error", name)
		}
	}
	for _, name := range []string{"file", ".hidden", "..foo"} {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) = %v", name, err)
		}
	}
	for _, path := range []string{"", "repo/file", "a/b/c"} {
		if err := ValidatePath(path); err != nil {
			t.Errorf("ValidatePath(%q) = %v", path, err)
		}
	}
	for _, path := range []string{"/abs", "a//b", "a/./b", "a/../b", "a\x00b"} {
		if err := ValidatePath(path); err == nil {
			t.Errorf("ValidatePath(%q) = nil, want error", path)
		}
	}
}

func TestDecodeReadDirResponseRejectsOversizedCount(t *testing.T) {
	var enc encoder
	enc.u32(0)     // DirTTLMS
	enc.u64(0)     // NextCookie
	enc.bool(true) // EOF
	enc.u32(10000) // count far larger than the remaining frame

	if _, err := DecodeReadDirResponse(enc.Bytes()); err == nil {
		t.Fatal("expected error for count exceeding frame size")
	}
}

func TestDecodeReadDirResponseEmpty(t *testing.T) {
	var enc encoder
	enc.u32(5)
	enc.u64(0)
	enc.bool(true)
	enc.u32(0)

	resp, err := DecodeReadDirResponse(enc.Bytes())
	if err != nil {
		t.Fatalf("empty readdir response: %v", err)
	}
	if !resp.EOF || len(resp.Entries) != 0 {
		t.Fatalf("unexpected response: %+v", resp)
	}
}
