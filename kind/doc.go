// Package kind is the contract of engine kinds (plan 0021, decision 7;
// plan 0022, decision 3): an engine implementation chosen by `engine:` in
// engine.yaml — stateless (reasonr-stateless) or a kind of another module —
// gets the shared part of the engine as a Host and gives an executor and
// background roles. The stores at the level of model values, the kernel,
// the executor and the test driver carry the compiler's types, so they are
// not in the contract of plugins (package port), which an adapter knows
// alone.
//
// The package is the surface only: the engine implements it inside
// (internal/kindcore), and a name is here when a kind, a test driver or a
// distribution uses it. A kind counts its metrics through the host by name
// (Host.Counter, Gauge, Histogram) and declares its own (RegisterMetrics).
package kind
