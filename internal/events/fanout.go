package events

// Fanout publishes every envelope to several sinks in order — e.g. the
// Kafka bridge AND the optional Dapr sidecar sink (Wave 24). Each sink
// is responsible for its own failure isolation (stream.BusAdapter and
// dapr.BusAdapter both log-and-swallow), so Fanout deliberately stops
// at nothing: one sink's panic is NOT isolated here because the engine
// SetBus contract is that publishers never fail.
type Fanout []Publisher

// Publish delivers e to every non-nil sink.
func (f Fanout) Publish(e Envelope) {
	for _, p := range f {
		if p != nil {
			p.Publish(e)
		}
	}
}
