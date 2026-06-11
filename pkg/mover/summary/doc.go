// Package summary builds the end-of-run artifact (CSV + JSON) from a list of
// JobResult records and uploads it to S3.
//
// Two CLI subcommands and the operator reconciler all call into here so the
// artifact format stays consistent across products. The CSV column order is
// frozen — auditors and downstream tools depend on it.
package summary
