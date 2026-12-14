package store

import (
	"errors"
	"testing"
)

const (
	idA = "018f3b1e-0000-7000-8000-00000000000a"
	idB = "018f3b1e-0000-7000-8000-00000000000b"
	idC = "018f3b1e-0000-7000-8000-00000000000c"
)

func evID(id, typ string, payload map[string]any) NewEvent {
	return NewEvent{ID: id, Type: typ, StreamID: "s1", Actor: "t", Payload: payload}
}

func countEvents(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantDuplicate(t *testing.T, what string, err error, id string) {
	t.Helper()
	var de *DuplicateError
	if !errors.As(err, &de) {
		t.Fatalf("%s: err %v, want a DuplicateError", what, err)
	}
	if de.ID != id {
		t.Fatalf("%s: duplicate id %s, want %s", what, de.ID, id)
	}
}

// A client that supplied its event ids and retries the same append gets the
// original result back, whether or not the stream has moved on since (#17).
func TestRetryOfALandedAppendReturnsTheOriginalResult(t *testing.T) {
	s := newTestStore(t)
	batch := []NewEvent{evID(idA, "AThing", map[string]any{"n": 1.0, "k": "v"}), evID(idB, "BThing", nil)}
	first, err := s.Append("acme", "s1", "note", 0, batch)
	if err != nil {
		t.Fatal(err)
	}
	if first.Replayed {
		t.Fatal("the first append is not a replay")
	}
	for _, moved := range []bool{false, true} {
		if moved { // someone else writes after us
			if _, err := s.Append("acme", "s1", "", 2, []NewEvent{ev("CThing")}); err != nil {
				t.Fatal(err)
			}
		}
		before := countEvents(t, s)
		again, err := s.Append("acme", "s1", "note", 0, batch)
		if err != nil {
			t.Fatalf("retry (stream moved=%v): %v", moved, err)
		}
		if !again.Replayed || again.Version != 2 || len(again.Events) != 2 {
			t.Fatalf("retry (stream moved=%v): %+v", moved, again)
		}
		for i := range again.Events {
			if again.Events[i].ID != first.Events[i].ID || again.Events[i].GlobalSeq != first.Events[i].GlobalSeq ||
				again.Events[i].Version != first.Events[i].Version || again.Events[i].RecordedAt != first.Events[i].RecordedAt {
				t.Fatalf("retry returned another event: %+v vs %+v", again.Events[i], first.Events[i])
			}
		}
		if countEvents(t, s) != before {
			t.Fatal("a retry wrote events")
		}
	}
}

// Any other use of an id that exists is a duplicate, never a concurrency
// conflict and never a second event.
func TestReusedEventIDIsADuplicate(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Append("acme", "s1", "", 0, []NewEvent{evID(idA, "AThing", map[string]any{"k": "v"}), evID(idB, "BThing", nil)}); err != nil {
		t.Fatal(err)
	}
	before := countEvents(t, s)

	_, err := s.Append("acme", "s1", "", 0, []NewEvent{evID(idA, "AThing", map[string]any{"k": "other"}), evID(idB, "BThing", nil)})
	wantDuplicate(t, "another payload", err, idA)
	_, err = s.Append("acme", "s1", "", 0, []NewEvent{evID(idA, "OtherThing", map[string]any{"k": "v"}), evID(idB, "BThing", nil)})
	wantDuplicate(t, "another type", err, idA)
	other := evID(idA, "AThing", map[string]any{"k": "v"})
	other.Actor = "someone-else"
	_, err = s.Append("acme", "s1", "", 0, []NewEvent{other, evID(idB, "BThing", nil)})
	wantDuplicate(t, "another actor", err, idA)
	_, err = s.Append("acme", "s1", "", 2, []NewEvent{evID(idA, "AThing", map[string]any{"k": "v"}), evID(idB, "BThing", nil)})
	wantDuplicate(t, "another position", err, idA)
	_, err = s.Append("acme", "s2", "", 0, []NewEvent{evID(idB, "BThing", nil)})
	wantDuplicate(t, "another stream", err, idB)
	// Batch boundaries are not recorded: every event sent is stored exactly as
	// sent, so the first half of the original batch is a retry too.
	if half, err := s.Append("acme", "s1", "", 0, []NewEvent{evID(idA, "AThing", map[string]any{"k": "v"})}); err != nil || !half.Replayed || half.Version != 1 {
		t.Fatalf("the first half of a landed batch: %+v, %v", half, err)
	}
	_, err = s.Append("acme", "s1", "", 2, []NewEvent{evID(idC, "CThing", nil), evID(idB, "BThing", nil)})
	wantDuplicate(t, "a new event with a used id beside it", err, idB)
	_, err = s.Append("acme", "s1", "", 0, []NewEvent{evID(idA, "AThing", map[string]any{"k": "v"}), evID(idB, "BThing", nil), ev("CThing")})
	wantDuplicate(t, "a longer batch", err, idA)
	// ids are unique across tenants: another tenant cannot reuse one, and
	// learns nothing but that.
	_, err = s.Append("globex", "s1", "", 0, []NewEvent{evID(idA, "AThing", map[string]any{"k": "v"}), evID(idB, "BThing", nil)})
	wantDuplicate(t, "another tenant", err, idA)
	// the same id twice in one batch
	_, err = s.Append("acme", "s9", "", 0, []NewEvent{evID(idC, "CThing", nil), evID(idC, "CThing", nil)})
	wantDuplicate(t, "twice in one batch", err, idC)

	if countEvents(t, s) != before {
		t.Fatal("a refused append wrote events")
	}
	// A stream that moved is still a concurrency conflict when the ids are new.
	_, err = s.Append("acme", "s1", "", 0, []NewEvent{evID(idC, "CThing", nil)})
	var ce *ConcurrencyError
	if !errors.As(err, &ce) || ce.Actual != 2 {
		t.Fatalf("new id on a moved stream: %v", err)
	}
}
