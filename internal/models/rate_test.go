package models_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/alternayte/assay/internal/fixtures"
	"github.com/alternayte/assay/internal/models"
	"github.com/alternayte/assay/internal/testkit"
)

// twoProcesses starts two servers on one database, with the answer function
// on the fake endpoint at the rate, and returns the gateways of both.
func twoProcesses(t *testing.T, rate any) (*fixtures.Models, *models.Gateway, *models.Gateway) {
	t.Helper()
	db := testkit.DB(t)
	one := testkit.StartOn(t, db)
	two := testkit.StartOn(t, db)
	admin := one.Setup("owner@acme.test")
	fake, openaiURL, _ := testkit.FakeModels(t)
	ep := testkit.CreateEndpoint(t, admin, "Fake", "openai", openaiURL, fixtures.FakeKey, nil)
	admin.Must(http.StatusNoContent, http.MethodPut, "/api/v1/models/endpoints/"+itoa(ep), map[string]any{
		"name": "Fake", "kind": "openai", "baseUrl": openaiURL, "extra": map[string]any{}, "ratePerSecond": rate,
	})
	testkit.SetFunction(t, admin, "answer", testkit.Function{Endpoint: ep, Model: "fake-chat"})
	fake.Reset()
	g1, g2 := one.Server.Models(), two.Server.Models()
	g1.Backoff, g2.Backoff = 10*time.Millisecond, 10*time.Millisecond
	return fake, g1, g2
}

func TestSCN_MOD_010_RateSharedAcrossProcesses(t *testing.T) {
	const rate, calls = 10.0, 6
	fake, g1, g2 := twoProcesses(t, rate)
	ctx := context.Background()
	req := models.ChatRequest{Messages: []models.Message{{Role: "user", Content: "Hello from Acme."}}}

	var wg sync.WaitGroup
	errs := make(chan error, 2*calls)
	for _, g := range []*models.Gateway{g1, g2} {
		for range calls {
			wg.Go(func() {
				_, err := g.Chat(ctx, models.Answer, req)
				errs <- err
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := fake.RequestsTo("/v1/chat/completions")
	if len(got) != 2*calls {
		t.Fatalf("want %d requests, got %d", 2*calls, len(got))
	}
	// One rate for both processes spaces the 12 requests over 1.1 s. A rate
	// per process sends them in 0.5 s.
	span := got[len(got)-1].At.Sub(got[0].At)
	if want := time.Duration(float64(len(got)-1) / rate * 0.85 * float64(time.Second)); span < want {
		t.Fatalf("%d requests in %v, want at least %v", len(got), span, want)
	}
}

func TestSCN_MOD_011_RetryAfterHoldsAllProcesses(t *testing.T) {
	fake, g1, g2 := twoProcesses(t, 4)
	ctx := context.Background()
	req := models.ChatRequest{Messages: []models.Message{{Role: "user", Content: "Hello from Acme."}}}
	fake.Queue("/v1/chat/completions", fixtures.Reply{Status: http.StatusTooManyRequests,
		Header: http.Header{"Retry-After": {"2"}}, Body: map[string]any{"error": map[string]any{"message": "slow down"}}})

	errs := make(chan error, 4)
	var wg sync.WaitGroup
	// The stream of the first process gets the 429.
	wg.Go(func() {
		_, err := g1.ChatStream(ctx, models.Answer, req, func(string) {})
		errs <- err
	})
	deadline := time.Now().Add(5 * time.Second)
	for len(fake.RequestsTo("/v1/chat/completions")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the first request did not arrive")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The second process sends plain and streaming calls during the hold.
	for range 2 {
		wg.Go(func() {
			_, err := g2.Chat(ctx, models.Answer, req)
			errs <- err
		})
	}
	wg.Go(func() {
		_, err := g2.ChatStream(ctx, models.Answer, req, func(string) {})
		errs <- err
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := fake.RequestsTo("/v1/chat/completions")
	if len(got) != 5 {
		t.Fatalf("want the 429 and 4 calls, got %d requests", len(got))
	}
	for _, r := range got[1:] {
		if d := r.At.Sub(got[0].At); d < 2*time.Second {
			t.Fatalf("a request came %v after the 429 with Retry-After 2", d)
		}
	}
}
