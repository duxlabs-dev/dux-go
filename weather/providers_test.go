package weather

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

// Home routers that answer A queries but drop AAAA ones are common. Go's resolver asks
// for both and can spend 10 s on the dropped one before using the A answer: a lookup
// that slow must still reach the provider. The host's resolv.conf sets how long the
// resolver really waits, so here the router is what takes the 10 s.
func TestLookupSurvivesSlowNameLookup(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(openMeteoFixture())
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	// Go's resolver makes a process wide channel on first use. One made inside the
	// bubble below would crash every later lookup outside it, so look up once here.
	offline := &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("offline")
	}}
	_, _ = offline.LookupHost(context.Background(), "weather.test")

	synctest.Test(t, func(t *testing.T) {
		resolver := &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
			client, router := net.Pipe()
			go slowAAAA(router)
			return ignoreDeadlines{client}, nil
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
		case elapsed < 10*time.Second:
			t.Errorf("the lookup took %s, the AAAA answer was not slow", elapsed)
		}
		// Fake time stands still while a kept-alive conn waits on the network, and a
		// lookup the dial gave up on runs on until the router answers.
		transport.CloseIdleConnections()
		time.Sleep(time.Minute)
	})
}

// ignoreDeadlines keeps the resolver from giving up on a query. Its timeout, attempts
// and server count come from the host's resolv.conf.
type ignoreDeadlines struct{ net.Conn }

func (ignoreDeadlines) SetDeadline(time.Time) error      { return nil }
func (ignoreDeadlines) SetReadDeadline(time.Time) error  { return nil }
func (ignoreDeadlines) SetWriteDeadline(time.Time) error { return nil }

// slowAAAA serves DNS over a stream conn like such a router: an A query gets 127.0.0.1
// at once, any other one gets an empty answer after 10 s.
func slowAAAA(conn net.Conn) {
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
	if end > len(query) {
		return
	}
	reply := append([]byte(nil), query[:end]...)
	reply[2], reply[3] = 0x81, 0x80          // response, recursion desired and available
	binary.BigEndian.PutUint16(reply[6:], 0) // no answers yet
	binary.BigEndian.PutUint16(reply[8:], 0)
	binary.BigEndian.PutUint16(reply[10:], 0)
	if binary.BigEndian.Uint16(query[end-4:]) == 1 { // A
		reply[7] = 1
		reply = append(reply,
			0xc0, 12, // the question's name
			0, 1, 0, 1, // A, IN
			0, 0, 0, 60, // TTL
			0, 4, 127, 0, 0, 1)
	} else {
		time.Sleep(10 * time.Second)
	}
	framed := binary.BigEndian.AppendUint16(nil, uint16(len(reply)))
	_, _ = conn.Write(append(framed, reply...))
}
