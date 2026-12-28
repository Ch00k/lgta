package forge

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestExplainNetwork checks that only an error of the network is put down to it, and not a server that refuses TLS or whose
// certificate is not trusted.
func TestExplainNetwork(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	server.StartTLS()
	t.Cleanup(server.Close)

	closed := httptest.NewServer(nil)
	closed.Close()

	old := &tls.Config{MaxVersion: tls.VersionTLS12} //nolint:gosec // the server has to refuse it

	for _, test := range []struct {
		name, address string
		config        *tls.Config
		start, detail string
	}{
		{"no connection", closed.URL, nil, "no answer from " + strings.TrimPrefix(closed.URL, "http://"), "refused"},
		{"refused TLS", server.URL, old, "Get ", "protocol version not supported"},
		{"untrusted certificate", server.URL, nil, "Get ", "failed to verify certificate"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: test.config}}

			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, test.address, nil)
			if err != nil {
				t.Fatal(err)
			}

			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()

				t.Fatal("got an answer")
			}

			got := ExplainNetwork(err).Error()
			if !strings.HasPrefix(got, test.start) || !strings.Contains(got, test.detail) {
				t.Errorf("got %q", got)
			}
		})
	}
}

// TestExplainNetworkHTTP2 checks the error when the connection ends before the answer, which HTTP/2 reports in its own way.
func TestExplainNetworkHTTP2(t *testing.T) {
	var server *httptest.Server

	server = httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("got a request over %s", r.Proto)
		}

		server.CloseClientConnections()
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader("review"))
	if err != nil {
		t.Fatal(err)
	}

	response, err := server.Client().Do(request)
	if err == nil {
		_ = response.Body.Close()

		t.Fatal("got an answer")
	}

	if got := ExplainNetwork(err).Error(); !strings.HasPrefix(got, "no answer from ") {
		t.Errorf("got %q", got)
	}
}
