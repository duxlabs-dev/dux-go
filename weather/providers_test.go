package weather

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

// Home routers that answer A queries but drop AAAA ones are common. Go's resolver asks
// for both and waits out the dropped one, 2 attempts of 5 s by default, before using
// the A answer: a lookup that slow must still reach the provider.
func TestLookupSurvivesDroppedAAAA(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(openMeteoFixture())
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		resolver := &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
			client, router := net.Pipe()
			go dropAAAA(router)
			return client, nil
		}}
		httpClient := newHTTPClient(resolver)
		transport := httpClient.Transport.(*http.Transport)
		transport.Proxy = nil
		client := New(Options{HTTPClient: httpClient})
		client.openMeteoURL = "http://weather.test:" + port + "/v1/forecast"

		started := time.Now()
		_, err := lookup(client, OpenMeteo)
		switch elapsed := time.Since(started); {
		case err != nil:
			t.Errorf("lookup after %s: %v", elapsed, err)
		case elapsed < 5*time.Second:
			t.Errorf("the lookup took %s, the AAAA query was not dropped", elapsed)
		}
		// Fake time stands still while a kept-alive conn waits on the network, and a
		// lookup the dial gave up on runs on until the resolver does.
		transport.CloseIdleConnections()
		time.Sleep(time.Minute)
	})
}

// dropAAAA serves DNS over a stream conn like such a router: an A query gets 127.0.0.1,
// an AAAA query no answer at all.
func dropAAAA(conn net.Conn) {
	defer conn.Close()
	var size [2]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return
	}
	query := make([]byte, binary.BigEndian.Uint16(size[:]))
	if _, err := io.ReadFull(conn, query); err != nil {
		return
	}
	// The question follows the 12 byte header: labels, then type and class.
	end := 12
	for end < len(query) && query[end] != 0 {
		end += int(query[end]) + 1
	}
	end += 5
	if end > len(query) || binary.BigEndian.Uint16(query[end-4:]) != 1 {
		// Hold the conn open until the resolver gives up on it.
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	reply := append([]byte(nil), query[:end]...)
	reply[2], reply[3] = 0x81, 0x80          // response, recursion desired and available
	binary.BigEndian.PutUint16(reply[6:], 1) // one answer
	binary.BigEndian.PutUint16(reply[8:], 0)
	binary.BigEndian.PutUint16(reply[10:], 0)
	reply = append(reply,
		0xc0, 12, // the question's name
		0, 1, 0, 1, // A, IN
		0, 0, 0, 60, // TTL
		0, 4, 127, 0, 0, 1)
	framed := binary.BigEndian.AppendUint16(nil, uint16(len(reply)))
	_, _ = conn.Write(append(framed, reply...))
}
