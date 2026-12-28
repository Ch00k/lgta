// Package releasetest stands in for GitHub releases in tests.
package releasetest

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// Server has releases that are signed with a key of its own.
type Server struct {
	Address string // of the releases
	Key     ed25519.PublicKey

	private  ed25519.PrivateKey
	mutex    sync.Mutex
	handlers map[string]http.HandlerFunc // by the path below the address
	requests []*http.Request
}

// New starts a server without a release.
func New(t *testing.T) *Server {
	t.Helper()

	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	s := &Server{Key: public, private: private, handlers: map[string]http.HandlerFunc{}}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)

	s.Address = server.URL + "/releases"

	return s
}

// Flags returns what the linker needs so that an lgta of this version takes its updates from the server.
func (s *Server) Flags(version string) string {
	const update = "-X github.com/Ch00k/lgta/internal/update."

	return "-X main.version=" + version + " " + update + "releasesURL=" + s.Address + " " +
		update + "publicKey=" + base64.StdEncoding.EncodeToString(s.Key)
}

// ServeHTTP answers a request and remembers it.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mutex.Lock()
	handler := s.handlers[strings.TrimPrefix(r.URL.Path, "/releases")]
	s.requests = append(s.requests, r)
	s.mutex.Unlock()

	if handler == nil {
		handler = http.NotFound
	}

	handler(w, r)
}

// Requests returns the requests so far.
func (s *Server) Requests() []*http.Request {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	return s.requests
}

// Handle answers requests for a path below the address in its own way.
func (s *Server) Handle(path string, handler http.HandlerFunc) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.handlers[path] = handler
}

// Publish makes a release the newest one, with the program for this system.
func (s *Server) Publish(version string, program []byte) {
	s.PublishFor(runtime.GOOS+"_"+runtime.GOARCH, version, program)
}

// PublishFor is Publish for another system.
func (s *Server) PublishFor(system, version string, program []byte) {
	name := "lgta_" + version + "_" + system
	sums := []byte(Sum(name, program))

	s.Handle("/download/"+version+"/"+name, Bytes(program))
	s.PublishSums(version, sums, s.Sign(sums))
}

// PublishSums makes a release the newest one, by its list of files and the signature of that.
func (s *Server) PublishSums(version string, sums, signature []byte) {
	for name, content := range map[string][]byte{"checksums.txt": sums, "checksums.txt.sig": signature} {
		s.Handle("/download/"+version+"/"+name, Bytes(content))

		// As on GitHub, the newest release is a redirect.
		s.Handle("/latest/download/"+name, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/releases/download/"+version+"/"+name, http.StatusFound)
		})
	}
}

// Sign signs a list of files as a release has it.
func (s *Server) Sign(sums []byte) []byte { return ed25519.Sign(s.private, sums) }

// Sum returns the line for a file in the list.
func Sum(name string, content []byte) string {
	return fmt.Sprintf("%x  %s\n", sha256.Sum256(content), name)
}

// Bytes answers with the content.
func Bytes(content []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(content) }
}
