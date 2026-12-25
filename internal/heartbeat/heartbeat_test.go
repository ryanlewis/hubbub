package heartbeat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A completed HTTP request is not a fed dead-man. A typo'd or rotated check
// URL answers 404 forever; treating that as success means the switch fires
// hours later against a hub that was healthy all along.
func TestPingRejectsNon2xx(t *testing.T) {
	for _, code := range []int{404, 410, 401, 500} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		p := &Pinger{TargetURL: srv.URL, Interval: time.Hour}
		err := p.ping(context.Background(), srv.Client())
		srv.Close()
		if err == nil {
			t.Errorf("dead-man service answered %d and the ping reported success", code)
		}
	}
}

func TestPingAccepts2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	p := &Pinger{TargetURL: srv.URL, Interval: time.Hour}
	if err := p.ping(context.Background(), srv.Client()); err != nil {
		t.Errorf("healthy ping = %v", err)
	}
}

// The tick is gated on the hub actually serving, not merely running.
func TestSelfProbeRequiresOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	p := &Pinger{SelfURL: srv.URL, Interval: time.Hour}
	if p.selfProbe(context.Background(), srv.Client()) {
		t.Error("a non-200 /health must withhold the ping")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Two failures on the way, and neither may end it: a hub that recovers has to go back
// to pinging, or the switch fires for good.
func TestRunPingsOnlyWhileTheHubAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type answer struct {
			host   string
			status int
		}
		var got []answer
		script := []answer{{"hub", 503}, {"hub", 200}, {"switch", 500}, {"hub", 200}, {"switch", 200}}
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		p := &Pinger{SelfURL: "http://hub/health", TargetURL: "http://switch/", Interval: time.Minute}
		p.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if len(got) == len(script) {
				return nil, errors.New("one request too many")
			}
			a := answer{r.URL.Host, script[len(got)].status}
			got = append(got, a)
			return &http.Response{StatusCode: a.status, Body: http.NoBody, Request: r}, nil
		})}
		go p.Run(ctx)
		time.Sleep(3 * p.Interval)
		synctest.Wait()
		if !slices.Equal(got, script) {
			t.Errorf("asked %v, want %v", got, script)
		}
	})
}
