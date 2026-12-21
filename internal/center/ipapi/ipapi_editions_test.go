package ipapi

import (
	"context"
	"testing"
)

func TestStoreOfflineDatabasesNilReaderAC2(t *testing.T) {
	got := (&Store{}).OfflineDatabases(context.Background())
	if got == nil || len(got) != 0 {
		t.Fatalf("AC2 nil reader = %#v", got)
	}
}
