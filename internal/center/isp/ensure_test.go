package isp

import (
	"context"
	"strings"
	"testing"
)

func TestEnsureCreditPreservedOrReplaced(t *testing.T) {
	ctx, db := context.Background(), newFake()
	if _, err := EnsureWithCredit(ctx, db, 7552, "Viettel", true); err != nil || !db.credit[7552] {
		t.Fatalf("credit not stored: %v", err)
	}
	if _, err := Ensure(ctx, db, 7552, "Viettel"); err != nil || !db.credit[7552] {
		t.Fatalf("plain Ensure must keep credit: %v", err)
	}
	if _, err := LinkAddressWithCredit(ctx, db, "203.0.113.1", 7552, "Viettel", false); err != nil || db.credit[7552] {
		t.Fatalf("credit not replaced: %v", err)
	}
}

func TestEnsureNilCreditClearsWhenIdentityChanges(t *testing.T) {
	ctx, db := context.Background(), newFake()
	if _, err := EnsureWithCredit(ctx, db, 7552, "Viettel", true); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(ctx, db, 7552, "Viettel Telecom"); err != nil || db.credit[7552] {
		t.Fatalf("changed organisation must drop the credit: %v", err)
	}
}

func TestStoreListAttribution(t *testing.T) {
	db := newFake()
	row := []any{"00000000-0000-4000-8000-000000000001", uint(7552), "Viettel", "Viettel", 1, nil, nil, nil, nil, nil}
	db.listRows = [][]any{row}
	store := &Store{DB: db}
	list, err := store.List(context.Background(), Query{})
	if _, has := list[0]["dbipCredit"]; err != nil || has || strings.Contains(db.lastSQL, "dbip_credited_at") {
		t.Fatalf("default list must not expose credit: %#v %v", list, err)
	}
	db.listRows = [][]any{append(append([]any{}, row...), true), append(append([]any{}, row...), false)}
	list, err = store.List(context.Background(), Query{IncludeAttribution: true})
	if err != nil || len(list) != 2 || list[0]["dbipCredit"] != true || !strings.Contains(db.lastSQL, "i.dbip_credited_at=i.updated_at") {
		t.Fatalf("opted-in list: %#v %v", list, err)
	}
	if _, has := list[1]["dbipCredit"]; has {
		t.Fatal("uncredited row must omit dbipCredit")
	}
}

func TestValidID(t *testing.T) {
	if !ValidID("00000000-0000-4000-8000-000000000001") {
		t.Fatal("expected valid UUID")
	}
	if ValidID("not-a-uuid") || ValidID("") {
		t.Fatal("expected invalid UUID")
	}
}

func TestViewNil(t *testing.T) {
	if View(nil) != nil {
		t.Fatal("nil entity must yield nil view")
	}
	v := View(&Entity{ID: "id", ASN: 7552, Organisation: "Viettel Group", Name: "Viettel"})
	if v["asn"].(uint) != 7552 || v["name"] != "Viettel" {
		t.Fatalf("unexpected view %#v", v)
	}
}
