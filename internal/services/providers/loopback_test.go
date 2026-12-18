package providers

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/models"
)

// GYST-217 c1: the accepted loopback matrix. Real TLS and real HTTP run
// against local servers only; the dialer maps the provider host names to them
// so no name is resolved and no real host is reached.
var loopbackHosts = []string{"api.github.com", "slack.com", "team.atlassian.net", "other.example"}

func loopbackCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "loopback test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true, DNSNames: loopbackHosts,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

type loopbackRig struct {
	mu                sync.Mutex
	originHits        int
	originAuth        []string
	targetDials       int
	client            *http.Client
	originAddr, tgtAd string
}

func newLoopbackRig(t *testing.T, originHost string, code int, location string) *loopbackRig {
	t.Helper()
	cert, pool := loopbackCert(t)
	r := &loopbackRig{}
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.originHits++
		r.originAuth = append(r.originAuth, req.Header.Get("Authorization"))
		r.mu.Unlock()
		if location != "" || code == 0 {
			w.Header().Set("Location", location)
		}
		w.WriteHeader(code)
	}))
	origin.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	origin.StartTLS()
	t.Cleanup(origin.Close)
	// The target server exists only so a followed redirect would have somewhere
	// to land; any connection to it is counted as a failure.
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	target.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	target.StartTLS()
	t.Cleanup(target.Close)
	r.originAddr, r.tgtAd = origin.Listener.Addr().String(), target.Listener.Addr().String()
	r.client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			d := &net.Dialer{}
			if host == originHost {
				return d.DialContext(ctx, network, r.originAddr)
			}
			r.mu.Lock()
			r.targetDials++
			r.mu.Unlock()
			return d.DialContext(ctx, network, r.tgtAd)
		},
	}}
	return r
}

func TestLoopbackNoRedirectMatrix(t *testing.T) {
	type prov struct {
		name, originHost string
		fetch            func(*http.Client) error
	}
	provs := []prov{
		{"github", "api.github.com", func(c *http.Client) error {
			_, err := (GitHub{Client: c, Token: fictionalToken}).Fetch(context.Background(), githubLink)
			return err
		}},
		{"slack", "slack.com", func(c *http.Client) error {
			_, err := (Slack{Client: c, Token: fictionalToken}).Fetch(context.Background(), slackLink)
			return err
		}},
		{"jira", "team.atlassian.net", func(c *http.Client) error {
			_, err := (Jira{Client: c, Email: "dev@example.test", Token: fictionalToken, BaseURL: "https://team.atlassian.net"}).
				Fetch(context.Background(), models.ExternalLink{URL: "https://team.atlassian.net/browse/GYST-1", ExternalKey: "GYST-1"})
			return err
		}},
	}
	locations := []string{
		"https://other.example/steal", "http://other.example/steal", "https://api.github.com/other",
		"https://slack.com/other", "https://team.atlassian.net/other", "/relative", "http://[MARKER217", "",
	}
	for _, p := range provs {
		for _, code := range []int{301, 302, 303, 307, 308} {
			for _, loc := range locations {
				t.Run(fmt.Sprintf("%s_%d_%q", p.name, code, loc), func(t *testing.T) {
					r := newLoopbackRig(t, p.originHost, code, loc)
					err := p.fetch(r.client)
					if !errors.Is(err, ErrRedirect) {
						t.Fatalf("err = %v, want ErrRedirect", err)
					}
					r.mu.Lock()
					defer r.mu.Unlock()
					if r.originHits != 1 || len(r.originAuth) != 1 || r.originAuth[0] == "" {
						t.Fatalf("origin hits=%d auth=%v, want one authenticated request", r.originHits, r.originAuth)
					}
					if r.targetDials != 0 {
						t.Fatalf("%d connection(s) to the redirect target, want 0 (no credential may reach it)", r.targetDials)
					}
				})
			}
		}
	}
}
