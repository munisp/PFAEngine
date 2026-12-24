package ledger

import (
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/events"
)

type fakeBus struct {
	mu   sync.Mutex
	envs []events.Envelope
}

func (f *fakeBus) Publish(e events.Envelope) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.envs = append(f.envs, e)
}

func (f *fakeBus) topics() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.envs))
	for _, e := range f.envs {
		out = append(out, e.Topic)
	}
	return out
}

func TestPostPublishesLedgerEntryPosted(t *testing.T) {
	l := New()
	bus := &fakeBus{}
	l.SetBus(bus)
	mustAccount := func(id string) {
		t.Helper()
		if err := l.OpenAccount(Account{ID: id, TenantID: "t1", Name: id, Type: Asset, Currency: "NGN"}); err != nil {
			t.Fatal(err)
		}
	}
	mustAccount("cash")
	mustAccount("member-rsa:p1")

	e, err := l.Post("t1", "contribution", "ref-1", []Posting{
		{AccountID: "cash", Debit: 125000},
		{AccountID: "member-rsa:p1", Credit: 125000},
	})
	if err != nil {
		t.Fatal(err)
	}
	envs := bus.envs
	if len(envs) != 1 {
		t.Fatalf("envelopes = %d, want 1", len(envs))
	}
	env := envs[0]
	if env.Topic != events.TopicLedgerPosted || env.TenantID != "t1" || env.AggregateID != e.ID {
		t.Fatalf("envelope = %+v", env)
	}
	if env.ID == "" || env.Payload == nil {
		t.Fatalf("envelope incomplete: %+v", env)
	}
}

func TestNilBusPostStillWorks(t *testing.T) {
	l := New() // no SetBus: must not panic
	if err := l.OpenAccount(Account{ID: "a", TenantID: "t1", Name: "a", Type: Asset, Currency: "NGN"}); err != nil {
		t.Fatal(err)
	}
	if err := l.OpenAccount(Account{ID: "b", TenantID: "t1", Name: "b", Type: Liability, Currency: "NGN"}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Post("t1", "m", "r", []Posting{{AccountID: "a", Debit: 100}, {AccountID: "b", Credit: 100}}); err != nil {
		t.Fatal(err)
	}
	l.SetBus(nil) // explicit nil is a no-op
	if _, err := l.Post("t1", "m", "r2", []Posting{{AccountID: "a", Debit: 100}, {AccountID: "b", Credit: 100}}); err != nil {
		t.Fatal(err)
	}
}
