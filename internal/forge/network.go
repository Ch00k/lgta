package forge

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
)

// ExplainNetwork says what to do about a request that got no answer. It returns any other error as it is.
func ExplainNetwork(err error) error {
	failed, ok := errors.AsType[*url.Error](err)
	if !ok || !failed.Timeout() && !isCut(failed.Err) {
		return err
	}

	host := failed.URL
	if address, err := url.Parse(failed.URL); err == nil {
		host = address.Host
	}

	return fmt.Errorf("no answer from %s; check your network connection (%w)", host, failed.Err)
}

// isCut reports whether there was no connection, or it ended early. When the two sides do not agree on TLS, the error has
// the same type, but the server did answer.
func isCut(err error) bool {
	failed, ok := errors.AsType[*net.OpError](err)
	if !ok {
		return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) // the second one with HTTP/2
	}

	return failed.Op != "remote error" && failed.Op != "local error"
}
