package mover

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestJobResultZeroValue(t *testing.T) {
	var r JobResult
	assert.Equal(t, Status(""), r.Status)
	assert.Zero(t, r.Bytes)
	assert.Zero(t, r.Duration)
	assert.Zero(t, r.AttemptNum)
	assert.Zero(t, r.ReferrersFound)
}

func TestImageRefFields(t *testing.T) {
	ref := ImageRef{
		Registry:   "registry.internal.example.com",
		Repository: "team-foo/api",
		Reference:  "v1.2.3",
	}
	assert.Equal(t, "team-foo/api", ref.Repository)
	assert.Equal(t, "v1.2.3", ref.Reference)
}

func TestStatusConstants(t *testing.T) {
	for _, s := range []Status{
		StatusPending, StatusInProgress, StatusSucceeded, StatusSkipped, StatusFailed,
	} {
		assert.NotEmpty(t, string(s))
	}
}

func TestJobResultDuration(t *testing.T) {
	r := JobResult{Duration: 250 * time.Millisecond}
	assert.Equal(t, 250*time.Millisecond, r.Duration)
}
