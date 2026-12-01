// Package stress contains standalone load, stress, concurrency, leak, and
// micro-benchmark suites for Pebble (bot-hub) subsystems.
//
// All tests run in strict isolation using temporary directories, ephemeral
// loopback ports, and fast in-process mocks without touching real user state,
// port 3789, or external APIs.
//
// By default, tests execute CI-friendly bounded stress workloads. Set
// PEBBLE_STRESS_HEAVY=1 to enable full high-concurrency soak workloads.
package stress
