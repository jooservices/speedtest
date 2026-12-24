package report

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

// slotTestID is a fixed, valid, synthetic UUID.
var slotTestID = strings.Repeat("1", 8) + "-" + strings.Repeat("1", 4) + "-4" + strings.Repeat("1", 3) + "-8" + strings.Repeat("1", 3) + "-" + strings.Repeat("1", 12)

func testSlot() *slotevidence.Slot {
	return &slotevidence.Slot{Revision: "3.7", Minute: 29400000}
}

func TestSlotValid(t *testing.T) {
	r := okResult(slotTestID)
	r.Slot = testSlot()
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
}

func TestSlotOmittedKeepsLegacyWire(t *testing.T) {
	r := okResult(slotTestID)
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"slot"`) {
		t.Fatalf("legacy wire contains slot: %s", data)
	}
}

func TestSlotInvalid(t *testing.T) {
	for _, s := range []slotevidence.Slot{
		{Revision: "", Minute: 29400000},
		{Revision: "03.7", Minute: 29400000},
		{Revision: "3", Minute: 29400000},
		{Revision: "3.7", Minute: 0},
		{Revision: "3.7", Minute: -1},
	} {
		slot := s
		r := okResult(slotTestID)
		r.Slot = &slot
		if r.Validate() == nil {
			t.Fatalf("Validate() accepted slot %+v", s)
		}
	}
}

func TestSlotForbiddenOnManual(t *testing.T) {
	r := okResult(slotTestID)
	r.Manual = true
	if err := r.Validate(); err != nil {
		t.Fatalf("manual without slot: Validate() = %v, want nil", err)
	}
	r.Slot = testSlot()
	if r.Validate() == nil {
		t.Fatal("Validate() accepted valid slot on manual result")
	}
}

func TestSlotReplayDecode(t *testing.T) {
	r := okResult(slotTestID)
	r.Slot = testSlot()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var got Result
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Slot, testSlot()) {
		t.Fatalf("replayed slot = %+v, want %+v", got.Slot, testSlot())
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("replayed Validate() = %v, want nil", err)
	}
}
