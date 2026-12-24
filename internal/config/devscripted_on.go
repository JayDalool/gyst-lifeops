//go:build devscripted

package config

// devScriptedBuild is true only in a binary made with -tags devscripted, which
// the Dockerfile, Makefile and compose file never use (guard test, GYST-339).
const devScriptedBuild = true
