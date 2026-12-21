//go:build race

package services

// raceBuild: the race detector slows everything several times, so timing
// bounds (GYST-200 J2-3, 1 s) are measured in the plain build only.
const raceBuild = true
