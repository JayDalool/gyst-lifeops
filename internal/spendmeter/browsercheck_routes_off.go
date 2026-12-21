//go:build !browsercheck

package spendmeter

// BrowsercheckRoutes is the plain build's half of the browser-check hook
// (GYST-305). It returns nil, which Meter reads as DefaultRoutes (the three
// real provider routes), and it reads no environment, so the plain build has
// no loopback route, no loopback string and no way to get one.
func BrowsercheckRoutes() []Route { return nil }
