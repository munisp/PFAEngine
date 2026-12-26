package events

import "testing"

type recPublisher struct{ got []Envelope }

func (r *recPublisher) Publish(e Envelope) { r.got = append(r.got, e) }

func TestFanoutPublishesToEverySink(t *testing.T) {
	a, b := &recPublisher{}, &recPublisher{}
	f := Fanout{a, nil, b}
	e := New(TopicMemberCreated, "t1", "m1", "test", map[string]string{"k": "v"})
	f.Publish(e)
	if len(a.got) != 1 || len(b.got) != 1 {
		t.Fatalf("fanout delivered a=%d b=%d, want 1/1", len(a.got), len(b.got))
	}
	if a.got[0].ID != e.ID || b.got[0].ID != e.ID {
		t.Fatalf("fanout rewrote envelope IDs")
	}
}

func TestFanoutEmptyIsNoop(t *testing.T) {
	Fanout(nil).Publish(New(TopicMemberCreated, "t1", "m1", "test", nil))
	Fanout{nil}.Publish(New(TopicMemberCreated, "t1", "m1", "test", nil))
}
