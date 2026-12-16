package lyrics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"
)

type lrclibStub struct {
	exact        *lrclibRecord
	records      []lrclibRecord
	searchStatus int
	calls        []string
}

func (s *lrclibStub) RoundTrip(req *http.Request) (*http.Response, error) {
	s.calls = append(s.calls, req.URL.Path)
	var body any = s.records
	status := max(s.searchStatus, http.StatusOK)
	if req.URL.Path == "/api/get" {
		body = s.exact
		if s.exact == nil {
			status = http.StatusNotFound
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(data)), Request: req}, nil
}

func TestLrclibSearchesWhenTheExactSignatureIsPlain(t *testing.T) {
	req := Request{Artist: "Anjan Dutta", Title: "2441139 (Bela Bose)", Album: "YouTube Music", Duration: 312 * time.Second}
	plain := lrclibRecord{TrackName: "2441139 (bela Bose)", ArtistName: "Anjan Dutta, Neel Dutta, Sovan Mukherjee", Duration: 312, PlainLyrics: "Chakrita ami peye gechi"}
	records := []lrclibRecord{
		plain,
		{TrackName: "Bela Bose", ArtistName: "Someone Else", Duration: 311, SyncedLyrics: "[00:22.20]Other song"},
		{TrackName: "2441139 (Bela Bose)", ArtistName: "Anjan Dutta", Duration: 318, SyncedLyrics: "[00:22.20]Farther cut"},
		{TrackName: "2441139 (bela Bose)", ArtistName: "Anjan Dutta; Neel Dutta; Sovan Mukherjee", Duration: 311, SyncedLyrics: "[00:22.20]Closest cut"},
		{TrackName: "2441139 (Bela Bose)", ArtistName: "Anjan Dutt", Duration: 303, SyncedLyrics: "[00:22.20]Short cut"},
	}
	for name, exact := range map[string]*lrclibRecord{"plain": &plain, "missing": nil} {
		t.Run(name, func(t *testing.T) {
			client := isolate(t)
			stub := &lrclibStub{exact: exact, records: records}
			client.http.Transport = stub
			got, err := client.fetchLrclib(context.Background(), req)
			if err != nil || len(got.Synced) != 1 || got.Synced[0].Text != "Closest cut" {
				t.Fatalf("got %+v, %v", got, err)
			}
			if len(stub.calls) != 2 || stub.calls[1] != "/api/search" {
				t.Fatalf("calls = %v", stub.calls)
			}
		})
	}

	t.Run("synced signature skips the search", func(t *testing.T) {
		client := isolate(t)
		stub := &lrclibStub{exact: &records[3], records: records}
		client.http.Transport = stub
		if got, err := client.fetchLrclib(context.Background(), req); err != nil || len(stub.calls) != 1 || got.Synced[0].Text != "Closest cut" {
			t.Fatalf("got %+v, %v, calls %v", got, err, stub.calls)
		}
	})

	t.Run("plain signature outranks plain search results", func(t *testing.T) {
		client := isolate(t)
		stub := &lrclibStub{exact: &plain, records: records[:2]}
		client.http.Transport = stub
		if got, err := client.fetchLrclib(context.Background(), req); err != nil || got.Plain != plain.PlainLyrics {
			t.Fatalf("got %+v, %v", got, err)
		}
	})

	t.Run("failed search is not answered with the plain signature", func(t *testing.T) {
		client := isolate(t)
		client.http.Transport = &lrclibStub{exact: &plain, searchStatus: http.StatusServiceUnavailable}
		var status *StatusError
		if got, err := client.fetchLrclib(context.Background(), req); !errors.As(err, &status) || got != nil {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
}

func TestLrclibBestIgnoresTopicChannelSuffix(t *testing.T) {
	req := Request{Artist: "Alexandria", Title: "The Fool", Duration: 175 * time.Second}
	records := []lrclibRecord{{TrackName: "The Fool", ArtistName: "Alexandria - Topic", Duration: 175, SyncedLyrics: "[00:00.81]line"}}
	if best := lrclibBest(records, req); best == nil {
		t.Fatal("topic channel upload was rejected")
	}
}

func TestLrclibBestPrefersWordSyncThenDuration(t *testing.T) {
	req := Request{Artist: "Artist", Title: "Track", Duration: 200 * time.Second}
	records := []lrclibRecord{
		{TrackName: "Track", ArtistName: "Artist", Duration: 200, SyncedLyrics: "[00:01.00]line"},
		{TrackName: "Track", ArtistName: "Artist", Duration: 206, SyncedLyrics: "[00:01.00]line", HasWordSync: true},
		{TrackName: "Track", ArtistName: "Artist", Duration: 204, SyncedLyrics: "[00:01.00]line", HasWordSync: true},
	}
	if best := lrclibBest(records, req); best == nil || best.Duration != 204 {
		t.Fatalf("best = %+v", best)
	}
	req.Duration = 0
	if best := lrclibBest(records, req); best == nil || best.Duration != 206 {
		t.Fatalf("without a duration, best = %+v", best)
	}
}

func TestLrclibDropsRushedWordSync(t *testing.T) {
	const paced = "[00:13.00]<00:13.00>Let <00:13.50>me <00:14.00>down <00:14.50>slowly"
	rushed := "[00:10.00]<00:10.00>If <00:10.05>you're <00:10.10>leaving, <00:10.15>baby\n" + paced
	for name, test := range map[string]struct {
		synced string
		words  bool
	}{"rushed": {rushed, false}, "paced": {paced, true}} {
		t.Run(name+" fetched", func(t *testing.T) {
			got, err := decodeLrclib(lrclibRecord{SyncedLyrics: test.synced})
			if err != nil || got.wordSynced() != test.words {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
		t.Run(name+" cached", func(t *testing.T) {
			client := isolate(t)
			denyNetwork(t, client)
			parsed, err := ParseLRC([]byte(test.synced))
			if err != nil {
				t.Fatal(err)
			}
			req := Request{Artist: "Fixture", Title: "Fixture", Providers: []Provider{LRCLIB}, CacheOnly: true}
			writeEntry(t, client, cacheKey(req), cacheEntry{Version: cacheVersion, Fetched: time.Now().Unix(), Source: LRCLIB, Lyrics: *parsed})
			got, err := client.Lookup(context.Background(), req)
			if err != nil || !got.Found || got.wordSynced() != test.words || got.Synced[len(got.Synced)-1].Start != 13 {
				t.Fatalf("got %+v, %v", got, err)
			}
			if !test.words && slices.ContainsFunc(got.Synced, func(line Line) bool { return line.End != 0 }) {
				t.Fatalf("rushed line ends kept: %+v", got.Synced)
			}
		})
	}
}
