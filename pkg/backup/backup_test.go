package backup

import (
	"context"
	"errors"
	"testing"
	"time"
)

type memoryReader map[string][]byte

func (m memoryReader) ReadBlob(_ context.Context, path string) ([]byte, error) {
	data, ok := m[path]
	if !ok {
		return nil, errors.New("not found")
	}
	return data, nil
}

func testManifest(data []byte) Manifest {
	return Manifest{
		ID:         "snap-1",
		CreatedAt:  time.Now().UTC(),
		Encryption: Encryption{Algorithm: "age"},
		Retention:  Retention{Daily: 14, Weekly: 8, Monthly: 12},
		Units: []UnitSnapshot{{
			Name: "guardian-state", Method: "prefix", Revision: "rev-1", Objects: 1,
			Checksums: map[string]string{"guardian/state.json": Checksum(data)},
		}},
	}
}

func TestManifestValidate(t *testing.T) {
	data := []byte("hello")
	valid := testManifest(data)
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	base := testManifest(data)
	cases := []Manifest{
		{Encryption: Encryption{Algorithm: "age"}, Retention: Retention{Daily: 1}, Units: base.Units},
		{ID: "x", Encryption: Encryption{Algorithm: "age"}, Retention: Retention{Daily: 1}},
		{ID: "x", Encryption: Encryption{Algorithm: "age"}, Retention: Retention{}},
		{ID: "x", Units: base.Units, Retention: Retention{Daily: 1}},
		{ID: "x", Encryption: Encryption{Algorithm: "age"}, Retention: Retention{Daily: 1}, Units: []UnitSnapshot{{Method: "prefix"}}},
		{ID: "x", Encryption: Encryption{Algorithm: "age"}, Retention: Retention{Daily: 1}, Units: []UnitSnapshot{{Name: "u"}}},
		{ID: "x", Encryption: Encryption{Algorithm: "age"}, Retention: Retention{Daily: 1}, Units: []UnitSnapshot{{Name: "u", Method: "m"}, {Name: "u", Method: "m"}}},
	}
	for i, c := range cases {
		if err := c.Validate(); err == nil {
			t.Fatalf("case %d: expected an error", i)
		}
	}
}

func TestVerifyManifest(t *testing.T) {
	data := []byte("hello")
	m := testManifest(data)
	reader := memoryReader{"guardian/state.json": data}
	if err := VerifyManifest(context.Background(), m, reader); err != nil {
		t.Fatalf("verify: %v", err)
	}
	// Corrupted object.
	if err := VerifyManifest(context.Background(), m, memoryReader{"guardian/state.json": []byte("tampered")}); err == nil {
		t.Fatal("expected a checksum mismatch")
	}
	// Missing object.
	if err := VerifyManifest(context.Background(), m, memoryReader{}); err == nil {
		t.Fatal("expected a read error")
	}
	// Invalid manifest.
	if err := VerifyManifest(context.Background(), Manifest{}, reader); err == nil {
		t.Fatal("expected a validation error")
	}
}

func TestCatalog(t *testing.T) {
	if len(Catalog) == 0 || len(RestoreOrder) == 0 {
		t.Fatal("catalog and restore order must not be empty")
	}
	if _, ok := Lookup("guardian-state"); !ok {
		t.Fatal("guardian-state must be in the catalog")
	}
	if _, ok := Lookup("missing"); ok {
		t.Fatal("missing component should not be found")
	}
}

func BenchmarkVerifyManifest(b *testing.B) {
	data := []byte("hello world")
	checksum := Checksum(data)
	m := Manifest{
		ID: "snap", Encryption: Encryption{Algorithm: "age"}, Retention: Retention{Daily: 1},
		Units: []UnitSnapshot{{Name: "u", Method: "prefix", Checksums: map[string]string{"p": checksum}}},
	}
	reader := memoryReader{"p": data}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := VerifyManifest(context.Background(), m, reader); err != nil {
			b.Fatal(err)
		}
	}
}
