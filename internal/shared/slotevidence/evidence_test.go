package slotevidence

import (
	"encoding/json"
	"testing"
	"time"
)

func TestMaxMinute(t *testing.T) {
	want := time.Date(9999, 12, 31, 23, 59, 0, 0, time.UTC).Unix() / 60
	if maxMinute != want {
		t.Fatalf("maxMinute = %d, want %d", maxMinute, want)
	}
}

func TestSlotRevision(t *testing.T) {
	cases := []struct {
		revision string
		want     bool
	}{
		{"0.0", true},
		{"1.2", true},
		{"10.20", true},
		{"9223372036854775807.9223372036854775807", true},
		{"9223372036854775808.0", false},
		{"0.9223372036854775808", false},
		{"", false},
		{"1", false},
		{".", false},
		{"1.", false},
		{".1", false},
		{"1.2.3", false},
		{"01.2", false},
		{"1.02", false},
		{"00.0", false},
		{"+1.2", false},
		{"-1.2", false},
		{"1.-2", false},
		{" 1.2", false},
		{"1.2 ", false},
		{"1. 2", false},
		{"1.2\n", false},
		{"1,2", false},
		{"a.1", false},
		{"1.b", false},
		{"\u0661.2", false},
	}
	for _, c := range cases {
		if got := (Slot{Revision: c.revision, Minute: 1}).Valid(); got != c.want {
			t.Errorf("revision %q: Valid() = %v, want %v", c.revision, got, c.want)
		}
	}
}

func TestSlotMinute(t *testing.T) {
	cases := []struct {
		minute int64
		want   bool
	}{
		{-1, false},
		{0, false},
		{1, true},
		{maxMinute, true},
		{maxMinute + 1, false},
	}
	for _, c := range cases {
		if got := (Slot{Revision: "1.2", Minute: c.minute}).Valid(); got != c.want {
			t.Errorf("minute %d: Valid() = %v, want %v", c.minute, got, c.want)
		}
	}
}

func TestSkipValid(t *testing.T) {
	ok := Skip{Engine: "ookla", Revision: "1.2", From: 10, Through: 20}
	cases := []struct {
		name string
		edit func(*Skip)
		want bool
	}{
		{"valid", func(*Skip) {}, true},
		{"librespeed", func(s *Skip) { s.Engine = "librespeed" }, true},
		{"single minute", func(s *Skip) { s.Through = s.From }, true},
		{"full range", func(s *Skip) { s.From, s.Through = 1, maxMinute }, true},
		{"local only engine", func(s *Skip) { s.Engine = "speedtestcli" }, false},
		{"empty engine", func(s *Skip) { s.Engine = "" }, false},
		{"engine case", func(s *Skip) { s.Engine = "Ookla" }, false},
		{"bad revision", func(s *Skip) { s.Revision = "01.2" }, false},
		{"empty revision", func(s *Skip) { s.Revision = "" }, false},
		{"from zero", func(s *Skip) { s.From = 0 }, false},
		{"from negative", func(s *Skip) { s.From = -5 }, false},
		{"through beyond max", func(s *Skip) { s.Through = maxMinute + 1 }, false},
		{"both beyond max", func(s *Skip) { s.From, s.Through = maxMinute+1, maxMinute+2 }, false},
		{"through before from", func(s *Skip) { s.Through = s.From - 1 }, false},
	}
	for _, c := range cases {
		s := ok
		c.edit(&s)
		if got := s.Valid(); got != c.want {
			t.Errorf("%s: Valid() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestHeartbeatValid(t *testing.T) {
	skip := Skip{Engine: "ookla", Revision: "1.1", From: 5, Through: 5}
	skips := func(n int) []Skip {
		out := make([]Skip, n)
		for i := range out {
			out[i] = skip
		}
		return out
	}
	cases := []struct {
		name string
		hb   Heartbeat
		want bool
	}{
		{"no skips", Heartbeat{Revision: "1.2"}, true},
		{"empty skips", Heartbeat{Revision: "1.2", Skips: []Skip{}}, true},
		{"previous revision skip", Heartbeat{Revision: "1.2", Skips: []Skip{skip}}, true},
		{"max skips", Heartbeat{Revision: "1.2", Skips: skips(MaxSkips)}, true},
		{"too many skips", Heartbeat{Revision: "1.2", Skips: skips(MaxSkips + 1)}, false},
		{"bad revision", Heartbeat{Revision: "1"}, false},
		{"empty revision", Heartbeat{}, false},
		{"invalid skip", Heartbeat{Revision: "1.2", Skips: []Skip{skip, {Engine: "ookla", Revision: "1.2", From: 6, Through: 5}}}, false},
	}
	for _, c := range cases {
		if got := c.hb.Valid(); got != c.want {
			t.Errorf("%s: Valid() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestJSONFields(t *testing.T) {
	skip := Skip{Engine: "librespeed", Revision: "3.4", From: 7, Through: 9}
	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"slot", Slot{Revision: "1.2", Minute: 5}, `{"revision":"1.2","minute":5}`},
		{"skip", skip, `{"engine":"librespeed","revision":"3.4","from":7,"through":9}`},
		{"heartbeat nil skips", Heartbeat{Revision: "1.2"}, `{"revision":"1.2"}`},
		{"heartbeat empty skips", Heartbeat{Revision: "1.2", Skips: []Skip{}}, `{"revision":"1.2"}`},
		{"heartbeat skips", Heartbeat{Revision: "1.2", Skips: []Skip{skip}},
			`{"revision":"1.2","skips":[{"engine":"librespeed","revision":"3.4","from":7,"through":9}]}`},
	}
	for _, c := range cases {
		got, err := json.Marshal(c.value)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if string(got) != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}
