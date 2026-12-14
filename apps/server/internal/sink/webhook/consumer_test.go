package webhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"git-event-hub/internal/sink"
	"git-event-hub/internal/sink/sinktest"
	"git-event-hub/pkg/prevents"
)

func TestNewHMACSignsTheRawBodyWithTheGivenSecret(t *testing.T) {
	c := &capture{}
	srv := httptest.NewServer(http.HandlerFunc(c.handler))
	defer srv.Close()
	s, err := NewHMAC(srv.URL, "consumer-secret")
	if err != nil {
		t.Fatal(err)
	}
	outs, err := s.Deliver(context.Background(), []prevents.Event{sinktest.Event("a")})
	if err != nil || len(outs) != 1 || outs[0].State != sink.Acked {
		t.Fatalf("outs = %+v err = %v", outs, err)
	}
	want := "sha256=" + sink.HMACHex([]byte("consumer-secret"), c.bodies[0])
	if got := c.headers[0].Get("X-Signature-256"); got != want {
		t.Fatalf("X-Signature-256 = %q, want %q", got, want)
	}
}

func TestNewHMACRefusesABadURLOrAnEmptySecret(t *testing.T) {
	if _, err := NewHMAC("ftp://x", "s"); err == nil {
		t.Fatal("a non-http URL must be refused")
	}
	if _, err := NewHMAC("http://hook.test/x", ""); err == nil {
		t.Fatal("an empty secret must be refused")
	}
}
