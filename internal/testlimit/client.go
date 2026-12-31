package testlimit

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
)

// Client returns a client that calls h without a network. A goroutine that waits
// for a socket stops the simulated time of a synctest bubble; with this client
// the time that an answer takes is simulated as well.
func Client(h http.Handler) *http.Client {
	return &http.Client{Transport: handlerTransport{h}}
}

type handlerTransport struct{ handler http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	in := httptest.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), bytes.NewReader(body))
	in.Header = req.Header.Clone()
	answer := make(chan *http.Response, 1)
	go func() {
		w := httptest.NewRecorder()
		t.handler.ServeHTTP(w, in)
		answer <- w.Result()
	}()
	select {
	case resp := <-answer:
		resp.Request = req
		return resp, nil
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
}
