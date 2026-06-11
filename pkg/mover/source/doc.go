// Package source talks to the source Distribution registry: catalog listing,
// per-repo tag listing, and manifest HEAD/GET. Auth is provided by the caller
// via a go-containerregistry authn.Authenticator (a Kubernetes Secret-backed
// bearer/basic credential for bulk; a per-user registry token for self-service).
package source
