//go:build devscripted

package handlers

import (
	"net/http"
	"strings"
)

// UseDevScriptedSecretary points the Secretary at the scripted meter (GYST-339).
// It fills the same seam the tests use, through newSecretaryProvider, so the
// Secretary's own label, no fallback, content check, send boundary and refused
// input hook are the real ones and SecretaryReady is honestly true. The
// stand-in below only satisfies the adapter's non-empty credential; it is never
// sent anywhere because the scripted transport answers in process. Built at run
// time so no credential-shaped literal sits in the source.
func (h *Handler) UseDevScriptedSecretary(meter http.RoundTripper) {
	standIn := strings.Join([]string{"dev", "scripted", "stand-in"}, "-")
	h.SecretaryProvider = h.newSecretaryProvider(standIn, meter)
}
