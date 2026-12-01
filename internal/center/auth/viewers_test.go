package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type fakeViewerStore struct {
	created        []string
	createErr      error
	listLimit      int
	listOffset     int
	deletedID      string
	deleteErr      error
	passwordHashes []string
}

func (f *fakeViewerStore) CreateViewer(_ context.Context, email, hash string) (Viewer, error) {
	f.created = append(f.created, email)
	f.passwordHashes = append(f.passwordHashes, hash)
	return Viewer{ID: "viewer-id", Email: email}, f.createErr
}

func (f *fakeViewerStore) ListViewers(_ context.Context, limit, offset int) ([]Viewer, int, error) {
	f.listLimit, f.listOffset = limit, offset
	return []Viewer{{ID: "viewer-id"}}, 7, nil
}

func (f *fakeViewerStore) DeleteViewer(_ context.Context, id string) error {
	f.deletedID = id
	return f.deleteErr
}

func TestViewerServiceCreateStoresTheNormalisedEmailAndAHash(t *testing.T) {
	store := &fakeViewerStore{}
	viewer, err := NewViewerService(store).Create(context.Background(), "  Family@Example.TEST ", "a long enough password")
	if err != nil || viewer.Email != "family@example.test" || len(store.created) != 1 || store.created[0] != "family@example.test" {
		t.Fatalf("Create = %+v, %v, stored %v", viewer, err, store.created)
	}
	if store.passwordHashes[0] == "a long enough password" || !VerifyPassword("a long enough password", store.passwordHashes[0]) {
		t.Fatal("the stored value is not an Argon2id hash of the password")
	}
}

func TestViewerServiceCreateRejectsInvalidInputBeforeTheStore(t *testing.T) {
	store := &fakeViewerStore{}
	service := NewViewerService(store)
	for name, test := range map[string]struct {
		email, password string
		want            error
	}{
		"empty e-mail":   {"", "a long enough password", ErrInvalidEmail},
		"not an e-mail":  {"not an address", "a long enough password", ErrInvalidEmail},
		"display name":   {"Name <a@b.test>", "a long enough password", ErrInvalidEmail},
		"short password": {"ok@example.test", "short", ErrPasswordPolicy},
	} {
		if _, err := service.Create(context.Background(), test.email, test.password); !errors.Is(err, test.want) {
			t.Errorf("%s: error = %v, want %v", name, err, test.want)
		}
	}
	if len(store.created) != 0 {
		t.Fatalf("a rejected request reached the store: %v", store.created)
	}
}

func TestViewerServiceCreateReportsATakenEmail(t *testing.T) {
	service := NewViewerService(&fakeViewerStore{createErr: ErrEmailTaken})
	if _, err := service.Create(context.Background(), "taken@example.test", "a long enough password"); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("a taken e-mail error = %v, want ErrEmailTaken", err)
	}
}

func TestViewerServiceListsPagesAndRemoves(t *testing.T) {
	store := &fakeViewerStore{deleteErr: ErrNotFound}
	service := NewViewerService(store)
	viewers, total, err := service.List(context.Background(), 3, 10)
	if err != nil || total != 7 || len(viewers) != 1 || store.listLimit != 10 || store.listOffset != 20 {
		t.Fatalf("List = %v, %d, %v; limit %d offset %d", viewers, total, err, store.listLimit, store.listOffset)
	}
	if err := service.Remove(context.Background(), "viewer-id"); !errors.Is(err, ErrNotFound) || store.deletedID != "viewer-id" {
		t.Fatalf("Remove error = %v, id %q", err, store.deletedID)
	}
}

func TestPostgresStoreCreateViewer(t *testing.T) {
	failure := errors.New("insert failed")
	created := time.Date(2026, 11, 30, 19, 0, 0, 0, time.FixedZone("ICT", 7*3600))
	ok := &PostgresStore{pool: &storeTestPool{queryValues: []any{created}}}
	viewer, err := ok.CreateViewer(context.Background(), "v@example.test", "hash")
	if err != nil || viewer.Email != "v@example.test" || viewer.ID == "" || !viewer.CreatedAt.Equal(created) || viewer.CreatedAt.Location() != time.UTC {
		t.Fatalf("CreateViewer = %+v, %v", viewer, err)
	}
	duplicate := &PostgresStore{pool: &storeTestPool{queryErr: &pgconn.PgError{Code: "23505"}}}
	if _, err := duplicate.CreateViewer(context.Background(), "v@example.test", "hash"); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("a unique violation error = %v, want ErrEmailTaken", err)
	}
	other := &PostgresStore{pool: &storeTestPool{queryErr: failure}}
	if _, err := other.CreateViewer(context.Background(), "v@example.test", "hash"); !errors.Is(err, failure) {
		t.Fatalf("an insert error = %v", err)
	}
	original := rand.Reader
	defer func() { rand.Reader = original }()
	rand.Reader = failingRandomReader{}
	if _, err := ok.CreateViewer(context.Background(), "v@example.test", "hash"); err == nil {
		t.Fatal("CreateViewer accepted an unavailable random source")
	}
}

func TestPostgresStoreListViewersDecodesOnePage(t *testing.T) {
	list := &PostgresStore{pool: &storeTestPool{queryRows: []storeTestRow{{values: []any{2}}, {values: []any{[]byte(`[{"id":"a","email":"a@example.test","createdAt":"2026-11-30T19:00:00+07:00"},{"id":"b","email":"b@example.test","createdAt":"2026-11-30T13:00:00Z"}]`)}}}}}
	viewers, total, err := list.ListViewers(context.Background(), 25, 0)
	if err != nil || total != 2 || len(viewers) != 2 || viewers[1].Email != "b@example.test" || viewers[0].CreatedAt.Hour() != 12 || viewers[0].CreatedAt.Location() != time.UTC {
		t.Fatalf("ListViewers = %+v, %d, %v", viewers, total, err)
	}
}

func TestPostgresStoreListViewersReturnsAnEmptySliceForNoViewers(t *testing.T) {
	empty := &PostgresStore{pool: &storeTestPool{queryRows: []storeTestRow{{values: []any{0}}, {values: []any{[]byte(`[]`)}}}}}
	if viewers, total, err := empty.ListViewers(context.Background(), 25, 0); err != nil || total != 0 || viewers == nil || len(viewers) != 0 {
		t.Fatalf("an empty page = %#v, %d, %v", viewers, total, err)
	}
}

func TestPostgresStoreListViewersReportsQueryAndDecodeFailures(t *testing.T) {
	failure := errors.New("query failed")
	for name, rows := range map[string][]storeTestRow{
		"count fails":  {{err: failure}},
		"list fails":   {{values: []any{1}}, {err: failure}},
		"invalid JSON": {{values: []any{1}}, {values: []any{[]byte(`{`)}}},
	} {
		if _, _, err := (&PostgresStore{pool: &storeTestPool{queryRows: rows}}).ListViewers(context.Background(), 25, 0); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestPostgresStoreDeleteViewer(t *testing.T) {
	failure := errors.New("delete failed")
	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{rows: 1}}}}).DeleteViewer(context.Background(), "id"); err != nil {
		t.Fatalf("DeleteViewer success error = %v", err)
	}
	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{rows: 0}}}}).DeleteViewer(context.Background(), "id"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteViewer of a missing or non-viewer account error = %v, want ErrNotFound", err)
	}
	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{err: failure}}}}).DeleteViewer(context.Background(), "id"); !errors.Is(err, failure) {
		t.Fatalf("DeleteViewer error = %v", err)
	}
}
