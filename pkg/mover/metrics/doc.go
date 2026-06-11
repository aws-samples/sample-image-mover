// Package metrics owns the Prometheus collectors emitted by the shared engine.
// Both products register these collectors. Bulk and self-service add product-
// specific collectors on top — see docs/01-prd-bulk-migration.md §6.8 and
// docs/02-prd-self-service.md §6.9.
package metrics
