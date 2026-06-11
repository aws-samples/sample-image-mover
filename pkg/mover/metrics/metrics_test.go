/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollectors_RecordJob(t *testing.T) {
	c := New()
	reg := prometheus.NewRegistry()
	c.MustRegister(reg)

	c.RecordJob("Succeeded", "111111111111", 1024, 12.5)
	c.RecordJob("Succeeded", "111111111111", 2048, 8.0)
	c.RecordJob("Failed", "222222222222", 0, 30.0)
	c.RecordJob("Skipped", "111111111111", 0, 0.0)

	// JobsTotal: 2 succeeded for acct 111, 1 failed for acct 222, 1 skipped for acct 111.
	assert.Equal(t, 2.0, testutil.ToFloat64(c.JobsTotal.WithLabelValues("Succeeded", "111111111111")))
	assert.Equal(t, 1.0, testutil.ToFloat64(c.JobsTotal.WithLabelValues("Failed", "222222222222")))
	assert.Equal(t, 1.0, testutil.ToFloat64(c.JobsTotal.WithLabelValues("Skipped", "111111111111")))

	// Bytes: only the two succeeded jobs contribute (skipped reports 0).
	assert.Equal(t, 3072.0, testutil.ToFloat64(c.BytesCopiedTotal.WithLabelValues("111111111111")))
}

func TestCollectors_RecordJob_SkippedDoesNotEnterDuration(t *testing.T) {
	c := New()
	reg := prometheus.NewRegistry()
	c.MustRegister(reg)

	c.RecordJob("Skipped", "111", 0, 0.001) // would otherwise pollute the histogram

	got := dumpMetric(t, reg, "image_mover_job_duration_seconds")
	assert.NotContains(t, got, `status="Skipped"`, "Skipped jobs must not appear in the duration histogram")
}

func TestCollectors_NilSafe(t *testing.T) {
	var c *Collectors // intentionally nil
	// None of these should panic.
	c.RecordJob("Succeeded", "x", 0, 0)
	c.RecordFilterSkip("repo_glob")
	c.RecordThrottle("x")
	c.RecordDestAuthRefresh("x", "ok")
	c.RecordReferrer("signature", "copied")
	c.RecordReferrerDiscovery("referrers_api")
	c.SetBulkRunProgress("run-1", 0.5)
	assert.Nil(t, c.Collectors())
}

func TestCollectors_FilterAndThrottle(t *testing.T) {
	c := New()
	reg := prometheus.NewRegistry()
	c.MustRegister(reg)

	c.RecordFilterSkip("repo_glob")
	c.RecordFilterSkip("repo_glob")
	c.RecordFilterSkip("max_age")
	c.RecordThrottle("111111111111")

	assert.Equal(t, 2.0, testutil.ToFloat64(c.FilterSkippedTotal.WithLabelValues("repo_glob")))
	assert.Equal(t, 1.0, testutil.ToFloat64(c.FilterSkippedTotal.WithLabelValues("max_age")))
	assert.Equal(t, 1.0, testutil.ToFloat64(c.ThrottleTotal.WithLabelValues("111111111111")))
}

func TestCollectors_BulkRunProgress(t *testing.T) {
	c := New()
	reg := prometheus.NewRegistry()
	c.MustRegister(reg)

	c.SetBulkRunProgress("bulk-2026-05", 0.42)
	c.SetBulkRunProgress("bulk-2026-05", 0.78) // overwrite same migration_id
	c.SetBulkRunProgress("other-run", 0.10)

	assert.Equal(t, 0.78, testutil.ToFloat64(c.BulkRunProgress.WithLabelValues("bulk-2026-05")))
	assert.Equal(t, 0.10, testutil.ToFloat64(c.BulkRunProgress.WithLabelValues("other-run")))
}

func TestCollectors_Referrers(t *testing.T) {
	c := New()
	reg := prometheus.NewRegistry()
	c.MustRegister(reg)

	c.RecordReferrer("signature", "copied")
	c.RecordReferrer("sbom", "skipped")
	c.RecordReferrer("attestation", "failed")
	c.RecordReferrerDiscovery("referrers_api")
	c.RecordReferrerDiscovery("tag_scheme")
	c.RecordReferrerDiscovery("tag_scheme")

	assert.Equal(t, 1.0, testutil.ToFloat64(c.ReferrersTotal.WithLabelValues("signature", "copied")))
	assert.Equal(t, 1.0, testutil.ToFloat64(c.ReferrersTotal.WithLabelValues("attestation", "failed")))
	assert.Equal(t, 2.0, testutil.ToFloat64(c.ReferrerDiscoveryTotal.WithLabelValues("tag_scheme")))
}

func TestReferrerKind(t *testing.T) {
	cases := []struct {
		tag, mediaType, want string
	}{
		{"sha256-abc.sig", "", "signature"},
		{"sha256-abc.sbom", "", "sbom"},
		{"sha256-abc.att", "", "attestation"},
		{"", "application/vnd.dev.cosign.simplesigning.v1+json", "signature"},
		{"", "application/spdx+sbom", "sbom"},
		{"", "application/vnd.in-toto+json", "attestation"},
		{"", "application/vnd.oci.image.manifest.v1+json", "other"},
		{"", "", "other"},
	}
	for _, tc := range cases {
		t.Run(tc.tag+"/"+tc.mediaType, func(t *testing.T) {
			assert.Equal(t, tc.want, ReferrerKind(tc.tag, tc.mediaType))
		})
	}
}

func TestCollectors_Registerable(t *testing.T) {
	c := New()
	reg := prometheus.NewRegistry()
	require.NotPanics(t, func() { c.MustRegister(reg) })
}

// dumpMetric returns the text-format dump of the named metric family. We use
// this rather than testutil.ToFloat64 when we need to inspect *which* labels
// were observed, which the typed helpers don't expose directly.
func dumpMetric(t *testing.T, reg *prometheus.Registry, name string) string {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() == name {
			return f.String()
		}
	}
	return ""
}

// Sanity: RecordJob status label spelling matches what we expect downstream.
// If anyone renames the strings, this would need a coordinated update across
// the engine, the collector, and dashboards.
func TestStatusLabelsAreConsistent(t *testing.T) {
	c := New()
	reg := prometheus.NewRegistry()
	c.MustRegister(reg)
	c.RecordJob("Succeeded", "x", 1, 1)
	c.RecordJob("Failed", "x", 0, 1)
	c.RecordJob("Skipped", "x", 0, 0)

	dump := dumpMetric(t, reg, "image_mover_jobs_total")
	for _, s := range []string{"Succeeded", "Failed", "Skipped"} {
		assert.True(t, strings.Contains(dump, s), "expected status=%q in dump: %s", s, dump)
	}
}
