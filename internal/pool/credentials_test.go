package pool

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

type fakeCredd struct {
	calls    int
	requests []htcondor.CredRequest
	deadline time.Duration
	url      string
	err      error
}

func (f *fakeCredd) CheckCreds(ctx context.Context, requests []htcondor.CredRequest) (string, error) {
	f.calls++
	f.requests = requests
	if d, ok := ctx.Deadline(); ok {
		f.deadline = time.Until(d)
	}
	return f.url, f.err
}

func credsPool(f *fakeCredd) (*HTCondor, *bytes.Buffer) {
	var logs bytes.Buffer
	h := NewHTCondor("i", config.HTCondor{}, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	h.newCredd = func() creddChecker { return f }
	return h, &logs
}

func TestCheckCredsAsksForNothingInParticular(t *testing.T) {
	f := &fakeCredd{}
	h, _ := credsPool(f)
	h.checkCreds(context.Background())
	if f.calls != 1 {
		t.Fatalf("credd asked %d times, want 1", f.calls)
	}
	// condor_submit names no services and lets the credd add its own.
	if f.requests != nil {
		t.Errorf("requests = %v, want none", f.requests)
	}
	if f.deadline <= 0 || f.deadline > credsTimeout {
		t.Errorf("deadline %v, want within %v", f.deadline, credsTimeout)
	}
}

func TestCheckCredsRemembersAnAnswer(t *testing.T) {
	for name, f := range map[string]*fakeCredd{
		"yes":     {},
		"refused": {err: &htcondor.CheckCredsRefusal{Reason: "no credmon"}},
		"url":     {url: "https://example.org/authorize"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := credsPool(f)
			h.checkCreds(context.Background())
			h.checkCreds(context.Background())
			if f.calls != 1 {
				t.Errorf("credd asked %d times, want 1", f.calls)
			}
		})
	}
}

func TestCheckCredsAsksAgainAfterAFailure(t *testing.T) {
	f := &fakeCredd{err: errors.New("connection refused")}
	h, logs := credsPool(f)
	h.checkCreds(context.Background())
	h.checkCreds(context.Background())
	if f.calls != 2 {
		t.Errorf("credd asked %d times, want 2", f.calls)
	}
	if !strings.Contains(logs.String(), "connection refused") {
		t.Errorf("failure not logged:\n%s", logs)
	}
}

func TestCheckCredsAsksAgainOnceStale(t *testing.T) {
	f := &fakeCredd{}
	h, _ := credsPool(f)
	h.checkCreds(context.Background())
	h.credsChecked = time.Now().Add(-credsFresh - time.Second)
	h.checkCreds(context.Background())
	if f.calls != 2 {
		t.Errorf("credd asked %d times, want 2", f.calls)
	}
}

func TestCheckCredsLogsAnAuthorizationURL(t *testing.T) {
	f := &fakeCredd{url: "https://example.org/authorize"}
	h, logs := credsPool(f)
	h.checkCreds(context.Background())
	if !strings.Contains(logs.String(), "https://example.org/authorize") {
		t.Errorf("URL not logged:\n%s", logs)
	}
}

func TestNoCreddForAScheddGivenByAddress(t *testing.T) {
	h := NewHTCondor("i", config.HTCondor{ScheddAddress: "<127.0.0.1:9618>"}, nil, slog.New(slog.DiscardHandler))
	addr, err := h.creddAddress(context.Background())
	if addr != "" || err != nil {
		t.Errorf("creddAddress = %q, %v; want none", addr, err)
	}
}
