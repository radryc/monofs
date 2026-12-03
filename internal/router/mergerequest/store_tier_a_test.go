package mergerequest

import (
	"context"
	"errors"
	"testing"

	"github.com/radryc/monofs/pkg/authz"
)

type errOwners struct{ err error }

func (e errOwners) OwnsAll(context.Context, []string, authz.Identity) (bool, []string, error) {
	return false, nil, e.err
}

func TestTierA_CreateValidation(t *testing.T) {
	s := NewStore(nil)
	if _, err := s.Create("", "p", []string{"p/a"}, "t", "d"); err == nil {
		t.Fatal("empty author should fail")
	}
	if _, err := s.Create("alice", "p", nil, "t", "d"); err == nil {
		t.Fatal("empty paths should fail")
	}
	p, err := s.Create("alice", "p", []string{"p/a"}, "t", "d")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.ID != "mr-1" {
		t.Fatalf("ID = %q", p.ID)
	}
	got, ok := s.Get(p.ID)
	if !ok || got.Paths[0] != "p/a" {
		t.Fatalf("Get = %+v, %v", got, ok)
	}
	if _, ok := s.Get("missing"); ok {
		t.Fatal("Get(missing) should be false")
	}
}

func TestTierA_ApproveValidation(t *testing.T) {
	owners := ownedBy{owners: map[string]bool{"owner": true}}
	s := NewStore(owners)
	ctx := context.Background()
	p, _ := s.Create("author", "part", []string{"part/x"}, "t", "d")
	owner := authz.Identity{Subject: "owner"}

	if _, err := s.Approve(ctx, p.ID, authz.Identity{}); err == nil {
		t.Fatal("anonymous approver should fail")
	}
	if _, err := s.Approve(ctx, "missing", owner); err == nil {
		t.Fatal("missing proposal should fail")
	}
	if _, err := s.Approve(ctx, p.ID, authz.Identity{Subject: "author"}); err == nil {
		t.Fatal("author cannot approve own proposal")
	}
	if _, err := s.Approve(ctx, p.ID, authz.Identity{Subject: "stranger"}); err == nil {
		t.Fatal("non-owner cannot approve")
	}

	// A non-open proposal cannot be approved again.
	if _, err := s.Approve(ctx, p.ID, owner); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if _, err := s.Approve(ctx, p.ID, owner); err == nil {
		t.Fatal("approving an approved proposal should fail")
	}

	// An already-recorded approver is not appended twice.
	p2, _ := s.Create("author", "part", []string{"part/x"}, "t", "d")
	s.proposals[p2.ID].Approvals = []string{"owner"}
	again, err := s.Approve(ctx, p2.ID, owner)
	if err != nil {
		t.Fatalf("Approve with existing approval: %v", err)
	}
	if len(again.Approvals) != 1 {
		t.Fatalf("Approvals = %v, want one entry", again.Approvals)
	}
	if !contains(again.Approvals, "owner") {
		t.Fatal("contains should find an existing approver")
	}
	if contains(again.Approvals, "nobody") {
		t.Fatal("contains should not find a stranger")
	}
}

func TestTierA_ApproveOwnerErrors(t *testing.T) {
	ctx := context.Background()
	ownerIdent := authz.Identity{Subject: "owner"}

	s := NewStore(nil)
	p, _ := s.Create("author", "part", []string{"part/x"}, "t", "d")
	if _, err := s.Approve(ctx, p.ID, ownerIdent); err == nil {
		t.Fatal("nil ownership checker should fail")
	}

	s2 := NewStore(errOwners{err: errors.New("boom")})
	p2, _ := s2.Create("author", "part", []string{"part/x"}, "t", "d")
	if _, err := s2.Approve(ctx, p2.ID, ownerIdent); err == nil {
		t.Fatal("ownership error should propagate")
	}

	// Unowned paths are reported.
	s3 := NewStore(ownedBy{owners: map[string]bool{}})
	p3, _ := s3.Create("author", "part", []string{"part/x"}, "t", "d")
	if _, err := s3.Approve(ctx, p3.ID, ownerIdent); err == nil {
		t.Fatal("non-owner should be rejected")
	}
}

func TestTierA_MergeAndRejectValidation(t *testing.T) {
	owners := ownedBy{owners: map[string]bool{"owner": true}}
	s := NewStore(owners)
	ctx := context.Background()
	owner := authz.Identity{Subject: "owner"}

	p, _ := s.Create("author", "part", []string{"part/x"}, "t", "d")
	if _, err := s.Merge(ctx, "missing", owner); err == nil {
		t.Fatal("merge of missing proposal should fail")
	}
	if _, err := s.Merge(ctx, p.ID, owner); err == nil {
		t.Fatal("merge of unapproved proposal should fail")
	}

	approved, err := s.Approve(ctx, p.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	_ = approved
	if _, err := s.Merge(ctx, p.ID, authz.Identity{Subject: "stranger"}); err == nil {
		t.Fatal("non-owner merge should fail")
	}
	if _, err := s.Merge(ctx, p.ID, owner); err != nil {
		t.Fatalf("owner merge: %v", err)
	}
	if _, err := s.Merge(ctx, p.ID, owner); err == nil {
		t.Fatal("re-merging a merged proposal should fail")
	}

	if _, err := s.Reject(ctx, "missing", owner); err == nil {
		t.Fatal("reject of missing proposal should fail")
	}
	if _, err := s.Reject(ctx, p.ID, owner); err == nil {
		t.Fatal("reject of a merged proposal should fail")
	}

	// Reject an approved proposal.
	p2, _ := s.Create("author2", "part", []string{"part/y"}, "t", "d")
	if _, err := s.Approve(ctx, p2.ID, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reject(ctx, p2.ID, authz.Identity{Subject: "stranger"}); err == nil {
		t.Fatal("non-owner reject should fail")
	}
	rejected, err := s.Reject(ctx, p2.ID, owner)
	if err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if rejected.State != StateRejected {
		t.Fatalf("State = %s, want rejected", rejected.State)
	}
}

func TestTierA_ListFiltersByPartition(t *testing.T) {
	s := NewStore(nil)
	_, _ = s.Create("a", "one", []string{"one/x"}, "t", "d")
	_, _ = s.Create("b", "two", []string{"two/x"}, "t", "d")
	if got := s.List("one"); len(got) != 1 || got[0].Partition != "one" {
		t.Fatalf("List(one) = %+v", got)
	}
	if got := s.List(""); len(got) != 2 {
		t.Fatalf("List(all) = %d, want 2", len(got))
	}
	if got := s.List("none"); len(got) != 0 {
		t.Fatalf("List(none) = %+v", got)
	}
}

func TestTierA_CreateReturnsCopy(t *testing.T) {
	s := NewStore(nil)
	p, _ := s.Create("a", "one", []string{"one/x"}, "t", "d")
	p.Title = "changed"
	p.Paths[0] = "mutated"
	got, _ := s.Get(p.ID)
	if got.Title != "t" {
		t.Fatalf("Create leaked internal pointer: %q", got.Title)
	}
	if got.Paths[0] != "one/x" {
		t.Fatalf("Create leaked the Paths slice: %v", got.Paths)
	}
	got.Paths[0] = "again"
	list := s.List("")
	if list[0].Paths[0] != "one/x" {
		t.Fatalf("List leaked the Paths slice: %v", list[0].Paths)
	}
}
