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

package controller

import "github.com/go-logr/logr"

// jobLogger adapts a controller-runtime logr.Logger to the engine's Logger
// interface, threading migration_id (and friends) through every per-job line.
type jobLogger struct {
	log         logr.Logger
	migrationID string
}

// newJobLogger returns a Logger that writes to base and tags every record
// with migration_id=<id>. base should already be scoped to the controller's
// component name; the resulting lines look like:
//
//	{"level":"info","msg":"job","migration_id":"bulk-2026-05",
//	 "job_id":"abcd...","source":"src/r:tag","dest":"...:v1",
//	 "status":"Succeeded","attempt":1,"duration_sec":3.2,"bytes":12345}
func newJobLogger(base logr.Logger, migrationID string) *jobLogger {
	return &jobLogger{
		log:         base.WithValues("migration_id", migrationID),
		migrationID: migrationID,
	}
}

// Job implements run.Logger.
func (l *jobLogger) Job(jobID, src, dst, status string, attempt int, dur float64, bytes int64, err error) {
	kvs := []interface{}{
		"job_id", jobID,
		"source", src,
		"dest", dst,
		"status", status,
		"attempt", attempt,
		"duration_sec", dur,
		"bytes", bytes,
	}
	if err != nil {
		l.log.Error(err, "job", kvs...)
		return
	}
	l.log.Info("job", kvs...)
}
