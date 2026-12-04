package store

import (
	"path/filepath"
	"testing"
)

func TestSplitPartsDeliveredInOrder(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, err := s.Enqueue("POST", "w1", "tok", "", []Payload{{"application/json", []byte(`{"content":"single"}`)}}); err != nil {
		t.Fatal(err)
	}
	ids, err := s.Enqueue("POST", "w2", "tok", "thread_id=9", []Payload{
		{"application/json", []byte(`{"content":"1"}`)},
		{"application/json", []byte(`{"content":"2"}`)},
		{"multipart/form-data; boundary=x", []byte(`3`)},
	})
	if err != nil || len(ids) != 3 {
		t.Fatalf("enqueue parts: %v %v", ids, err)
	}

	want := []struct {
		payload     string
		part, parts int
		query       string
	}{
		{`{"content":"single"}`, 1, 1, ""},
		{`{"content":"1"}`, 1, 3, "thread_id=9"},
		{`{"content":"2"}`, 2, 3, "thread_id=9"},
		{`3`, 3, 3, "thread_id=9"},
	}
	for i, w := range want {
		m, err := s.NextPending()
		if err != nil || m == nil {
			t.Fatalf("step %d: %v %v", i, m, err)
		}
		if string(m.Payload) != w.payload || m.Part != w.part || m.Parts != w.parts || m.Query != w.query {
			t.Fatalf("step %d: got payload=%s part=%d/%d query=%q", i, m.Payload, m.Part, m.Parts, m.Query)
		}
		if err := s.MarkSent(m.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRejectedExcludedFromDepthAndPartsHiddenForSingle(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	s.Enqueue("POST", "w", "tok", "", []Payload{{"application/json", []byte(`{}`)}})
	ids, _ := s.Enqueue("POST", "w", "tok", "", []Payload{{"application/json", []byte(`a`)}, {"application/json", []byte(`b`)}})
	if err := s.MarkRejected(ids[0], "HTTP 400"); err != nil {
		t.Fatal(err)
	}

	if d, _ := s.QueueDepth(); d != 2 {
		t.Errorf("queue depth = %d, want 2", d)
	}
	if r, _ := s.RejectedCount(); r != 1 {
		t.Errorf("rejected = %d, want 1", r)
	}
	items, err := s.ListQueue()
	if err != nil || len(items) != 3 {
		t.Fatalf("list: %v %v", items, err)
	}
	if items[0].Parts != 0 || items[1].Part != 1 || items[1].Parts != 2 || items[1].Status != "rejected" || items[2].Part != 2 {
		t.Errorf("unexpected items: %+v", items)
	}
}

func TestMethodStoredAndReplayedInOrder(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	s.Enqueue("PATCH", "w", "tok", "", []Payload{{"application/json", []byte(`{"name":"new"}`)}})
	s.Enqueue("POST", "w", "tok", "", []Payload{{"application/json", []byte(`{"content":"hi"}`)}})

	for _, want := range []string{"PATCH", "POST"} {
		m, err := s.NextPending()
		if err != nil || m == nil || m.Method != want {
			t.Fatalf("want %s next, got %+v err=%v", want, m, err)
		}
		s.MarkSent(m.ID)
	}

	s.Enqueue("PATCH", "w", "tok", "", []Payload{{"application/json", []byte(`{}`)}})
	items, _ := s.ListQueue()
	if len(items) != 1 || items[0].Method != "PATCH" {
		t.Fatalf("ListQueue should expose method: %+v", items)
	}
}
