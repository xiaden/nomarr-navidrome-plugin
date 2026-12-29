package main

// Each test names the requirement it proves. Requirements come from the
// Navidrome 0.64 plugin host contract (plugins/host_*.go at v0.64.2) and the
// Nomarr navidrome v1 API (nomarr/interfaces/api/v1/navidrome_v1_if.py).

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/metadata"
	"github.com/navidrome/navidrome/plugins/pdk/go/types"
)

func cfgMap(m map[string]string) configSource {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

var baseConfig = map[string]string{
	"nomarr_url": "https://nomarr.example.org/",
}

// fakeKV stands in for Navidrome's plugin KV store.
type fakeKV map[string][]byte

// Retired mood mixes count as already deleted, so runs skip that job; tests
// of it use withFreshKV.
func withKV(t *testing.T, kv fakeKV) {
	withFreshKV(t, kv)
	get := kvGet
	kvGet = func(k string) ([]byte, bool, error) {
		if v, ok, err := get(k); ok || err != nil || !strings.HasPrefix(k, retiredMoodsKeyPrefix) {
			return v, ok, err
		}
		return []byte(`["danceable"]`), true, nil
	}
}

func withFreshKV(t *testing.T, kv fakeKV) {
	oldGet, oldSet, oldDel := kvGet, kvSet, kvDelete
	kvGet = func(k string) ([]byte, bool, error) { v, ok := kv[k]; return v, ok, nil }
	kvSet = func(k string, v []byte) error { kv[k] = v; return nil }
	kvDelete = func(k string) error { delete(kv, k); return nil }
	t.Cleanup(func() { kvGet, kvSet, kvDelete = oldGet, oldSet, oldDel })
}

// enrolledKV holds credentials from an earlier enrolment.
func enrolledKV() fakeKV {
	raw, _ := json.Marshal(storedCredentials{Credential: "k-secret", ClientID: "c1", CodeHash: codeHash("old-code"),
		BaseURL: "https://nomarr.example.org"})
	return fakeKV{credentialsKey: raw}
}

// withConfig installs the settings and an already enrolled KV store.
func withConfig(t *testing.T, m map[string]string) {
	old := configFunc
	configFunc = cfgMap(m)
	t.Cleanup(func() { configFunc = old })
	withKV(t, enrolledKV())
}

func enrolledConfig(t *testing.T) pluginConfig {
	withConfig(t, baseConfig)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func withSend(t *testing.T, f func(host.HTTPRequest) (*host.HTTPResponse, error)) {
	oldSend, oldSleep := sendFunc, sleepFunc
	sendFunc = f
	sleepFunc = func(time.Duration) {}
	t.Cleanup(func() { sendFunc, sleepFunc = oldSend, oldSleep })
}

func withMatch(t *testing.T, f func([]types.SongRef, host.MatchOptions) ([]*types.Track, error)) {
	old := matchFunc
	matchFunc = f
	t.Cleanup(func() { matchFunc = old })
}

func jsonResp(status int32, v any) *host.HTTPResponse {
	b, _ := json.Marshal(v)
	return &host.HTTPResponse{StatusCode: status, Body: b, Headers: map[string]string{}}
}

// REQ config: a URL that is not absolute http(s) or that carries credentials
// is refused before any request is sent; settings hold no secret fields.
func TestParseConfigRejectsUnsafeSettings(t *testing.T) {
	cases := map[string]map[string]string{
		"no url":       {},
		"relative url": {"nomarr_url": "nomarr:8356"},
		"ftp url":      {"nomarr_url": "ftp://x"},
		"creds in url": {"nomarr_url": "https://u:p@x"},
		"public http":  {"nomarr_url": "http://nomarr.example.org"},
	}
	for name, m := range cases {
		if _, err := parseConfig(cfgMap(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The credential crosses the local network in plain http, nothing else.
	for _, ok := range []string{"http://nomarr:8356", "http://192.168.1.5:8356", "http://nomarr.lan", "http://127.0.0.1"} {
		if _, err := parseConfig(cfgMap(map[string]string{"nomarr_url": ok})); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	cfg, err := parseConfig(cfgMap(baseConfig))
	if err != nil || cfg.BaseURL != "https://nomarr.example.org" || cfg.Backbone != defaultBackbone || cfg.APIKey != "" {
		t.Fatalf("valid config: %+v %v", cfg, err)
	}
}

// REQ outside-LAN: when enrolment returned a Cloudflare Access service token it
// is sent with every request, next to the enrolled credential; redirects are not followed.
func TestRequestsCarryBearerAndAccessToken(t *testing.T) {
	cfg := enrolledConfig(t)
	cfg.CFClientID, cfg.CFClientSecret = "cid", "csec"
	var got host.HTTPRequest
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		got = r
		return jsonResp(200, map[string]any{}), nil
	})
	var out map[string]any
	if err := postJSON(cfg, "/p", map[string]int{}, &out, time.Second, 1); err != nil {
		t.Fatal(err)
	}
	if got.Headers["Authorization"] != "Bearer k-secret" || got.Headers["CF-Access-Client-Id"] != "cid" ||
		got.Headers["CF-Access-Client-Secret"] != "csec" || !got.NoFollowRedirects || got.URL != "https://nomarr.example.org/p" {
		t.Fatalf("request: %+v", got)
	}
}

// REQ errors: an Access login redirect and a rejected key are reported by
// cause, and the key never appears in the error text.
func TestErrorsNameCauseWithoutLeakingKey(t *testing.T) {
	cfg := enrolledConfig(t)
	cases := []struct {
		status int32
		ctype  string
		want   string
	}{
		{302, "", "Cloudflare Access"},
		{401, "application/json", "enrolment code"}, // Nomarr's own answer
		{401, "text/html", "Access service token"},  // Access without (valid) service token
	}
	for _, c := range cases {
		status, want, ctype := c.status, c.want, c.ctype
		withSend(t, func(host.HTTPRequest) (*host.HTTPResponse, error) {
			return &host.HTTPResponse{StatusCode: status, Headers: map[string]string{
				"Location": "https://x.cloudflareaccess.com/", "Content-Type": ctype, "Cf-Ray": "abc"}}, nil
		})
		err := postJSON(cfg, "/p", 1, &struct{}{}, time.Second, 3)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "k-secret") {
			t.Errorf("status %d: %v", status, err)
		}
	}
}

// REQ retries: transient failures (transport, 502/503/504/429) are retried up to
// the attempt limit; a 4xx answer is not retried.
func TestRetriesOnlyTransientFailures(t *testing.T) {
	cfg := enrolledConfig(t)
	calls := 0
	withSend(t, func(host.HTTPRequest) (*host.HTTPResponse, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("dial timeout")
		}
		if calls == 2 {
			return jsonResp(503, nil), nil
		}
		return jsonResp(200, map[string]string{"status": "ok"}), nil
	})
	var out map[string]string
	if err := postJSON(cfg, "/p", 1, &out, time.Second, 3); err != nil || calls != 3 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	calls = 0
	withSend(t, func(host.HTTPRequest) (*host.HTTPResponse, error) { calls++; return jsonResp(422, nil), nil })
	if err := postJSON(cfg, "/p", 1, &out, time.Second, 3); err == nil || calls != 1 {
		t.Fatalf("422 retried: calls=%d err=%v", calls, err)
	}
}

// REQ instant mix: the seed is described from the library track (album and
// duration included), and Nomarr's answers go back as matcher references
// (name, artist, album, duration) for Navidrome to resolve. No Subsonic calls.
func TestInstantMixDescribesSeedAndReturnsRefs(t *testing.T) {
	withConfig(t, baseConfig)
	withMatch(t, func(refs []types.SongRef, _ host.MatchOptions) ([]*types.Track, error) {
		if len(refs) != 1 || refs[0].ID != "mf1" {
			t.Fatalf("seed lookup: %+v", refs)
		}
		return []*types.Track{{ID: "mf1", Title: "Song", Artist: "Artist", Album: "Album", Duration: 200.4, TrackNumber: 3}}, nil
	})
	var sent similarRequest
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		_ = json.Unmarshal(r.Body, &sent)
		dur := 181000
		return jsonResp(200, similarResponse{Songs: []songDescriptor{{Title: "Other", Artist: "B", Album: "C", DurationMs: &dur}, {Title: ""}}}), nil
	})
	resp, err := (&nomarrPlugin{}).GetSimilarSongsByTrack(metadata.SimilarSongsByTrackRequest{ID: "mf1", Name: "Song", Artist: "Artist", Count: 900})
	if err != nil {
		t.Fatal(err)
	}
	if sent.Seed.Album != "Album" || sent.Seed.DurationMs == nil || *sent.Seed.DurationMs != 200400 || sent.Count != 500 || sent.BackboneID != "effnet" {
		t.Fatalf("sent: %+v", sent)
	}
	if len(resp.Songs) != 1 || resp.Songs[0].Name != "Other" || resp.Songs[0].Artists[0].Name != "B" || resp.Songs[0].DurationMs != 181000 {
		t.Fatalf("refs: %+v", resp.Songs)
	}
}

// REQ instant mix fallback: when the seed lookup fails, the request's own
// title/artist still make a usable seed.
func TestInstantMixSeedFallback(t *testing.T) {
	withMatch(t, func([]types.SongRef, host.MatchOptions) ([]*types.Track, error) {
		return nil, errors.New("no library permission")
	})
	d := seedDescriptor(metadata.SimilarSongsByTrackRequest{ID: "x", Name: "T", Artist: "A"})
	if d.Title != "T" || d.Artist != "A" {
		t.Fatalf("%+v", d)
	}
}

// REQ play history: every scrobble in the window is counted per track, read
// one bounded page per queued plays job with no total cap, most played first,
// ties broken by most recent.
func TestPlaysJobCountsEveryPageInBoundedSteps(t *testing.T) {
	enrolledConfig(t)
	old := scrobblesFunc
	t.Cleanup(func() { scrobblesFunc = old })
	oldNow := nowFunc
	t.Cleanup(func() { nowFunc = oldNow })
	// Only plays at or after 15 fall inside the mood window.
	nowFunc = func() time.Time { return time.Unix(15, 0).Add(moodRecentWindow) }
	const pages = 4
	calls := 0
	scrobblesFunc = func(user string, o host.ScrobbleOptions) ([]host.ScrobbleRef, *host.ScrobbleOptions, error) {
		if user != "ann" || o.FromTimestamp == nil || o.MaxItems != scrobblePage || o.Offset != calls*2 {
			t.Fatalf("call %d: user=%s opts=%+v", calls, user, o)
		}
		calls++
		page := []host.ScrobbleRef{{MediaFileID: "a", SubmissionTime: int64(10 * calls)}, {MediaFileID: "b", SubmissionTime: 30}}
		if calls == pages {
			return append(page[:1], host.ScrobbleRef{MediaFileID: "c", SubmissionTime: 5}), nil, nil
		}
		return page, &host.ScrobbleOptions{FromTimestamp: o.FromTimestamp, Descending: true, Offset: calls * 2, MaxItems: o.MaxItems}, nil
	}
	q := fakeQueue(t)
	if err := enqueue(job{Kind: "plays", User: userConfig{Username: "ann", Moods: []string{}, EnabledTypes: []string{}}, Start: true}); err != nil {
		t.Fatal(err)
	}
	var plays []job
	for len(*q) > 0 {
		var j job
		_ = json.Unmarshal((*q)[0], &j)
		if j.Kind != "plays" {
			plays = append(plays, j) // the describe job that follows the last page
			break
		}
		before := calls
		next := (*q)[0]
		*q = (*q)[1:]
		if _, err := runJob(next); err != nil {
			t.Fatal(err)
		}
		if calls != before+1 {
			t.Fatalf("a plays step made %d scrobble reads, want 1", calls-before)
		}
	}
	if calls != pages || len(plays) != 1 {
		t.Fatalf("calls=%d jobs=%+v", calls, plays)
	}
	got := describedStats(t)
	if len(got) != 3 || got[0].ID != "a" || got[0].Count != pages || got[0].Last != 40 ||
		got[1].ID != "b" || got[1].Count != pages-1 || got[2].ID != "c" || got[2].Recent != nil {
		t.Fatalf("%+v", got)
	}
}

// REQ 30 s limit / task payload: a heavy year (20,000 distinct tracks) is
// counted in the KV store, so the task payload between plays steps holds no
// counts and stays the same size however many tracks were played.
func TestPlayCountsStayOutOfTheTaskPayload(t *testing.T) {
	enrolledConfig(t)
	kv := enrolledKV()
	withKV(t, kv)
	old := scrobblesFunc
	t.Cleanup(func() { scrobblesFunc = old })
	calls := 0
	scrobblesFunc = func(_ string, o host.ScrobbleOptions) ([]host.ScrobbleRef, *host.ScrobbleOptions, error) {
		page := make([]host.ScrobbleRef, scrobblePage)
		for i := range page {
			page[i] = host.ScrobbleRef{MediaFileID: fmt.Sprintf("%022d", calls*scrobblePage+i), SubmissionTime: 1797000000}
		}
		calls++
		if calls == 4 {
			return page, nil, nil
		}
		return page, &host.ScrobbleOptions{FromTimestamp: o.FromTimestamp, Descending: true, Offset: calls * scrobblePage}, nil
	}
	q := fakeQueue(t)
	if err := enqueue(job{Kind: "plays", User: userConfig{Username: "ann"}, Start: true}); err != nil {
		t.Fatal(err)
	}
	first := len((*q)[0])
	for i := 0; i < 3; i++ {
		next := (*q)[0]
		*q = (*q)[1:]
		if _, err := runJob(next); err != nil {
			t.Fatal(err)
		}
		if len((*q)[0]) > first {
			t.Fatalf("step %d payload %d bytes, first %d", i, len((*q)[0]), first)
		}
	}
	if raw := kv[playCountKey("ann")]; len(raw) < 15000*22 {
		t.Fatalf("count in KV %d bytes", len(raw))
	}
	next := (*q)[0]
	*q = (*q)[1:]
	if _, err := runJob(next); err != nil {
		t.Fatal(err)
	}
	if _, left := kv[playCountKey("ann")]; left {
		t.Fatal("play count left in the KV store after ranking")
	}
}

// REQ every play counted once: a plays step that is retried after it saved
// its count reads the next page, not the same page again.
func TestRetriedPlaysStepNeverCountsAPageTwice(t *testing.T) {
	enrolledConfig(t)
	kv := enrolledKV()
	withKV(t, kv)
	old := scrobblesFunc
	t.Cleanup(func() { scrobblesFunc = old })
	scrobblesFunc = func(_ string, o host.ScrobbleOptions) ([]host.ScrobbleRef, *host.ScrobbleOptions, error) {
		if o.Offset == 0 {
			return []host.ScrobbleRef{{MediaFileID: "a", SubmissionTime: 20}}, &host.ScrobbleOptions{FromTimestamp: o.FromTimestamp, Descending: true, Offset: 1}, nil
		}
		return []host.ScrobbleRef{{MediaFileID: "a", SubmissionTime: 10}}, nil, nil
	}
	oldEnq := enqueueFunc
	t.Cleanup(func() { enqueueFunc = oldEnq })
	fail := true
	var q [][]byte
	enqueueFunc = func(_ string, payload []byte) (string, error) {
		if fail {
			fail = false
			return "", fmt.Errorf("queue down")
		}
		q = append(q, payload)
		return "t", nil
	}
	start, _ := json.Marshal(job{Kind: "plays", User: userConfig{Username: "ann"}, Start: true})
	if _, err := runJob(start); err == nil {
		t.Fatal("want the queue error, so the queue retries")
	}
	if _, err := runJob(start); err != nil { // the queue's retry of the same payload
		t.Fatal(err)
	}
	// Start resets the count: a retried first step counts page one once.
	for len(q) > 0 {
		var j job
		_ = json.Unmarshal(q[0], &j)
		next := q[0]
		q = q[1:]
		if j.Kind == "describe" {
			if got := describedStats(t); len(got) != 1 || got[0].Count != 2 {
				t.Fatalf("%+v", got)
			}
			return
		}
		if _, err := runJob(next); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("no describe job")
}

// REQ playlists: only the user's own playlists are updated; a same-named
// public playlist of another user is never overwritten.
func TestOwnedPlaylistsIgnoresOtherOwners(t *testing.T) {
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		if u.Path != "getPlaylists" || u.Query().Get("u") != "ann" {
			t.Fatalf("uri %s", uri)
		}
		return `{"subsonic-response":{"status":"ok","playlists":{"playlist":[
			{"id":"1","name":"Discovery","owner":"ann"},{"id":"2","name":"Familiar · bob","owner":"bob"},
			{"id":"3","name":"Happy Mix · ann","owner":"ann"},{"id":"4","name":"Your Mix · ann","owner":"ann"},
			{"id":"5","name":"Your Mix","owner":"ann"}]}}}`, nil
	}
	got, err := ownedPlaylists("ann")
	if err != nil || len(got) != 3 || got["Discovery"].ID != "1" || got["Happy Mix"].ID != "3" || got["Your Mix"].ID != "4" {
		t.Fatalf("%v %v", got, err)
	}
}

// REQ playlist names: every playlist the plugin writes carries its owner
// ("Happy Mix · ann"), so an admin, who sees every user's playlists, can tell
// them apart, and the plugin's comment, which marks it as the plugin's. One
// already named and marked is updated in place, by id, and nothing else.
func TestWritePlaylistNamesCarryTheOwner(t *testing.T) {
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	var calls []*url.URL
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		calls = append(calls, u)
		if u.Path == "createPlaylist" && u.Query().Get("name") != "" {
			return `{"subsonic-response":{"status":"ok","playlist":{"id":"7"}}}`, nil
		}
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	existing := map[string]ownedPlaylist{"Happy Mix": {ID: "3", Name: "Happy Mix", Display: "Happy Mix · ann", Marked: true}}
	if a, err := writePlaylist("ann", "Happy Mix", []string{"s1"}, existing); err != nil || a != "updated" || len(calls) != 1 {
		t.Fatalf("%q %v %v", a, err, calls)
	}
	if q := calls[0].Query(); q.Get("playlistId") != "3" || q.Get("name") != "" {
		t.Fatalf("%v", calls[0])
	}
	calls = nil
	if a, err := writePlaylist("ann", "Sad Mix", []string{"s1"}, existing); err != nil || a != "created" || len(calls) != 2 {
		t.Fatalf("%q %v %v", a, err, calls)
	}
	cr, up := calls[0].Query(), calls[1].Query()
	if cr.Get("name") != "Sad Mix · ann" || calls[1].Path != "updatePlaylist" || up.Get("playlistId") != "7" ||
		up.Get("comment") != playlistComment || up.Get("name") != "" {
		t.Fatalf("%v", calls)
	}
}

// REQ playlist ownership: the plugin touches only playlists it wrote. A
// marked playlist is found whatever owner name it carries (the user was
// renamed in Navidrome) and renamed; a user's own playlist named like one of
// the plugin's under another suffix is left alone.
func TestMarkedPlaylistsSurviveAUserRename(t *testing.T) {
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	var calls []*url.URL
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		calls = append(calls, u)
		if u.Path == "getPlaylists" {
			return `{"subsonic-response":{"status":"ok","playlists":{"playlist":[
				{"id":"1","name":"Discover Weekly · xiaden","owner":"lucian","comment":"` + playlistComment + `"},
				{"id":"2","name":"Hidden Gems · live","owner":"lucian"},
				{"id":"3","name":"Hidden Gems · lucian","owner":"lucian","comment":"` + playlistComment + `"}]}}}`, nil
		}
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	owned, err := ownedPlaylists("lucian")
	if err != nil || len(owned) != 2 || owned["Discover Weekly"].ID != "1" || owned["Hidden Gems"].ID != "3" {
		t.Fatalf("%+v %v", owned, err)
	}
	calls = nil
	if a, err := writePlaylist("lucian", "Discover Weekly", []string{"s"}, owned); err != nil || a != "updated and renamed" {
		t.Fatalf("%q %v", a, err)
	}
	if q := calls[1].Query(); q.Get("playlistId") != "1" || q.Get("name") != "Discover Weekly · lucian" || q.Get("comment") != "" {
		t.Fatalf("%v", calls)
	}
}

// describedStats is the played tracks the plays step left for describe.
func describedStats(t *testing.T) []playStat {
	t.Helper()
	raw, ok, _ := kvGet(describeKey("ann"))
	var st describeState
	if !ok || json.Unmarshal(raw, &st) != nil {
		t.Fatal("no describe state in the KV store")
	}
	return st.Stats
}

// fakeQueue records enqueued jobs so a test can run them in order.
func fakeQueue(t *testing.T) *[][]byte {
	var q [][]byte
	old := enqueueFunc
	enqueueFunc = func(name string, payload []byte) (string, error) {
		if name != playlistQueue {
			t.Fatalf("queue %q", name)
		}
		q = append(q, payload)
		return "t", nil
	}
	t.Cleanup(func() { enqueueFunc = old })
	return &q
}

// drain runs queued jobs until none are left, returning the job kinds run.
func drain(t *testing.T, q *[][]byte) []string {
	var kinds []string
	for len(*q) > 0 {
		next := (*q)[0]
		*q = (*q)[1:]
		var j job
		_ = json.Unmarshal(next, &j)
		kinds = append(kinds, j.Kind)
		if _, err := runJob(next); err != nil {
			t.Fatalf("%s job: %v", j.Kind, err)
		}
	}
	return kinds
}

// REQ playlists end to end: history -> descriptors -> Nomarr -> user-scoped
// match -> createPlaylist as that user, updating by id when the user owns one.
// REQ 30 s limit: the run is split into queued jobs, one bounded step each.
func TestGenerateForUserFlow(t *testing.T) {
	enrolledConfig(t)
	oldS, oldSub := scrobblesFunc, subsonicFunc
	t.Cleanup(func() { scrobblesFunc, subsonicFunc = oldS, oldSub })
	scrobblesFunc = func(string, host.ScrobbleOptions) ([]host.ScrobbleRef, *host.ScrobbleOptions, error) {
		return []host.ScrobbleRef{{MediaFileID: "p1", SubmissionTime: 100}, {MediaFileID: "p1", SubmissionTime: 150},
			{MediaFileID: "p1", SubmissionTime: 200}}, nil, nil
	}
	withMatch(t, func(refs []types.SongRef, o host.MatchOptions) ([]*types.Track, error) {
		if o.Username == "" { // describing played tracks
			return []*types.Track{{ID: "p1", Title: "Played", Artist: "A", Album: "X", Duration: 100, Year: 1999}}, nil
		}
		if o.Username != "ann" {
			t.Fatalf("scoped match for %q", o.Username)
		}
		return []*types.Track{{ID: "n1"}, nil, {ID: "n1"}}, nil
	})
	var gen generateRequest
	var body map[string]any
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		_ = json.Unmarshal(r.Body, &gen)
		_ = json.Unmarshal(r.Body, &body)
		return jsonResp(200, generateResponse{Status: "ok", Playlists: []generatedPlaylist{
			{PlaylistName: "Discovery", Songs: []songDescriptor{{Title: "S1", Artist: "A"}, {Title: "S2", Artist: "A"}, {Title: "S1", Artist: "A"}}},
		}}), nil
	})
	var calls []string
	subsonicFunc = func(uri string) (string, error) {
		calls = append(calls, uri)
		if strings.HasPrefix(uri, "getPlaylists") {
			return `{"subsonic-response":{"status":"ok","playlists":{"playlist":[{"id":"9","name":"Discovery","owner":"ann"}]}}}`, nil
		}
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	q := fakeQueue(t)
	if err := enqueue(job{Kind: "plays", User: userConfig{Username: "ann", Moods: []string{}, EnabledTypes: []string{"genre"}}}); err != nil {
		t.Fatal(err)
	}
	if kinds := strings.Join(drain(t, q), ","); kinds != "plays,describe,generate,seasons,write,cleanup,commit" {
		t.Fatalf("jobs: %s", kinds)
	}
	if gen.PlaylistType != "genre" {
		t.Fatalf("one type per generate call: %q", gen.PlaylistType)
	}
	if len(gen.Plays) != 1 || gen.Plays[0].Playcount != 3 || gen.Plays[0].Track.Title != "Played" || gen.Plays[0].LastPlayed != 200 {
		t.Fatalf("plays: %+v", gen.Plays)
	}
	// Nomarr gets only the fields it reads (agreed request shape).
	if keys := sortedKeys(body); keys != "playlist_type,plays,user_id" {
		t.Fatalf("request keys %s", keys)
	}
	track := body["plays"].([]any)[0].(map[string]any)["track"].(map[string]any)
	if keys := sortedKeys(track); keys != "album,album_artist,artist,disc_number,duration_ms,title,track_number" {
		t.Fatalf("played track keys %s", keys)
	}
	// The playlist still under its old name keeps its id and is renamed to
	// carry its owner.
	rename, _ := url.Parse(calls[len(calls)-1])
	if rename.Path != "updatePlaylist" || rename.Query().Get("playlistId") != "9" || rename.Query().Get("name") != "Discovery · ann" {
		t.Fatalf("rename: %s", calls[len(calls)-1])
	}
	create, _ := url.Parse(calls[len(calls)-2])
	cq := create.Query()
	if create.Path != "createPlaylist" || cq.Get("playlistId") != "9" || cq.Get("u") != "ann" || len(cq["songId"]) != 1 || cq.Get("songId") != "n1" {
		t.Fatalf("createPlaylist: %s", calls[len(calls)-2])
	}
}

// REQ playlists: a Subsonic failure envelope is an error, not a silent success.
func TestSubsonicFailureIsError(t *testing.T) {
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	subsonicFunc = func(string) (string, error) {
		return `{"subsonic-response":{"status":"failed","error":{"code":50,"message":"not authorized"}}}`, nil
	}
	if _, err := subsonicAs("createPlaylist", url.Values{}, "ann"); err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatal(err)
	}
}

// REQ users config: blank and duplicate usernames are dropped.
func TestParseUsers(t *testing.T) {
	u, err := parseUsers(`[{"username":" ann "},{"username":""},{"username":"ann"},{"username":"bob","max_songs":20}]`)
	if err != nil || len(u) != 2 || u[0].Username != "ann" || *u[1].MaxSongs != 20 {
		t.Fatalf("%+v %v", u, err)
	}
}

// REQ enrolment: a new code is traded once, without any credential, for a
// client credential and the Access token; both are kept in KV (never in the
// settings) and used on later requests. The same code is not spent twice.
func TestEnrolmentSpendsCodeOnceAndStoresCredentials(t *testing.T) {
	kv := fakeKV{}
	withKV(t, kv)
	old := configFunc
	configFunc = cfgMap(map[string]string{"nomarr_url": "https://nomarr.example.org", "enrolment_code": "code-1"})
	t.Cleanup(func() { configFunc = old })
	var enrolCalls int
	var enrolReq host.HTTPRequest
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		if strings.HasSuffix(r.URL, "/api/v1/navidrome/enroll") {
			enrolCalls++
			enrolReq = r
			id, sec := "cid", "csec"
			return jsonResp(200, enrolResponse{ClientID: "c9", Credential: "nmc1.c9.tok", CFClientID: &id, CFClientSecret: &sec}), nil
		}
		return jsonResp(200, map[string]any{}), nil
	})
	for i := 0; i < 2; i++ {
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.APIKey != "nmc1.c9.tok" || cfg.CFClientID != "cid" || cfg.CFClientSecret != "csec" {
			t.Fatalf("cfg: %+v", cfg)
		}
	}
	if enrolCalls != 1 {
		t.Fatalf("code spent %d times", enrolCalls)
	}
	var body enrolRequest
	_ = json.Unmarshal(enrolReq.Body, &body)
	if body.Code != "code-1" || enrolReq.Headers["Authorization"] != "" || enrolReq.Headers["CF-Access-Client-Id"] != "" {
		t.Fatalf("enrol request: %+v", enrolReq)
	}
	var stored storedCredentials
	if err := json.Unmarshal(kv[credentialsKey], &stored); err != nil || stored.Credential != "nmc1.c9.tok" ||
		strings.Contains(string(kv[credentialsKey]), "code-1") {
		t.Fatalf("stored: %s", kv[credentialsKey])
	}
}

// REQ enrolment: a refused code keeps the earlier credentials in use; with no
// earlier credentials the plugin reports that it is not enrolled.
func TestRefusedEnrolment(t *testing.T) {
	withSend(t, func(host.HTTPRequest) (*host.HTTPResponse, error) {
		return &host.HTTPResponse{StatusCode: 403, Body: []byte(`{"detail":"invalid"}`),
			Headers: map[string]string{"Content-Type": "application/json"}}, nil
	})
	settings := map[string]string{"nomarr_url": "https://nomarr.example.org", "enrolment_code": "spent"}
	withConfig(t, settings)
	cfg, err := loadConfig()
	if err != nil || cfg.APIKey != "k-secret" {
		t.Fatalf("earlier credentials dropped: %+v %v", cfg, err)
	}
	withKV(t, fakeKV{})
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("refused code: %v", err)
	}
	configFunc = cfgMap(baseConfig)
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "not enrolled") {
		t.Fatalf("no credentials: %v", err)
	}
}

// REQ mood mixes: describe queues one mood job per configured mood; each
// becomes the user's "<Mood> Mix" playlist. The request carries the play
// history (recent play times plus year counts), not a seed; Nomarr picks the
// seed. A 404 (nothing played carries the mood) leaves the playlist alone.
// Unset moods mean all five, an empty list none.
func TestMoodMixesSeedFromHistory(t *testing.T) {
	enrolledConfig(t)
	var reqs []moodRequest
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		if strings.HasSuffix(r.URL, "/playlist/generate") {
			return jsonResp(200, generateResponse{Status: "ok"}), nil
		}
		if r.Method == "GET" { // the seasons job
			return jsonResp(200, seasonsResponse{}), nil
		}
		var req moodRequest
		_ = json.Unmarshal(r.Body, &req)
		reqs = append(reqs, req)
		if req.Mood == "sad" {
			return &host.HTTPResponse{StatusCode: 404, Body: []byte(`{"detail":"no qualifying plays"}`), Headers: map[string]string{"Content-Type": "application/json"}}, nil
		}
		return jsonResp(200, moodResponse{Songs: []songDescriptor{{Title: "M1", Artist: "B"}}}), nil
	})
	withMatch(t, func(refs []types.SongRef, o host.MatchOptions) ([]*types.Track, error) {
		return []*types.Track{{ID: "m1", Title: "Played", Artist: "A"}}, nil
	})
	old, oldNow := subsonicFunc, nowFunc
	t.Cleanup(func() { subsonicFunc, nowFunc = old, oldNow })
	nowFunc = func() time.Time { return time.Unix(1000, 0) }
	stats := []playStat{{ID: "m1", Count: 7, Last: 100, Recent: []int64{100, 90}}}
	var names []string
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		if u.Path == "createPlaylist" {
			names = append(names, u.Query().Get("name"))
		}
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	q := fakeQueue(t)
	user := userConfig{Username: "ann", Moods: []string{"happy", "Sad", "bogus"}, EnabledTypes: []string{"familiar"}}
	if err := saveJSON(describeKey("ann"), describeState{Stats: stats}); err != nil {
		t.Fatal(err)
	}
	if err := enqueue(job{Kind: "describe", User: user}); err != nil {
		t.Fatal(err)
	}
	if kinds := strings.Join(drain(t, q), ","); kinds != "describe,generate,mood,mood,seasons,write,commit" {
		t.Fatalf("jobs: %s", kinds)
	}
	if strings.Join(names, ",") != "Happy Mix · ann" {
		t.Fatalf("names %v (a 404 must not write)", names)
	}
	r := reqs[0]
	if len(reqs) != 2 || r.Seed != nil || r.Now != 1000 || r.Count != defaultMoodSongs || len(r.History) != 1 ||
		r.History[0].Playcount != 7 || len(r.History[0].PlayTimes) != 2 {
		t.Fatalf("requests %+v", reqs)
	}
	if len(userMoods(userConfig{})) != 5 || len(userMoods(userConfig{Moods: []string{}})) != 0 {
		t.Fatal("unset moods must mean all, empty none")
	}
}

// REQ mood history: every recently played track is sent, even outside the
// year's top 200, alongside the top tracks (with no recent plays) for the
// fallback; tracks no longer in the library are left out.
func TestMoodHistoryCoversRecentAndTop(t *testing.T) {
	stats := make([]playStat, maxTopPlays+2)
	described := map[string]songDescriptor{}
	for i := range stats {
		id := fmt.Sprintf("t%d", i)
		stats[i] = playStat{ID: id, Count: 1000 - i}
		described[id] = songDescriptor{Title: id, Artist: "A"}
	}
	stats[maxTopPlays].Recent = []int64{5} // recent, outside the top 200
	delete(described, "t1")                // deleted since played
	h := moodHistory(stats, described)
	if len(h) != maxTopPlays || h[len(h)-1].Track.Title != fmt.Sprintf("t%d", maxTopPlays) || h[0].PlayTimes == nil {
		t.Fatalf("%d entries, last %+v", len(h), h[len(h)-1])
	}
	if len(topPlays(stats, described)) != maxTopPlays-1 {
		t.Fatal("topPlays must stop at the top 200 and skip deleted tracks")
	}
}

// REQ generate request: Nomarr builds the taste profile from all of the
// user's top 200 plays, so tracks played once or twice are sent too.
func TestTopPlaysKeepsRarelyPlayedTracks(t *testing.T) {
	stats := []playStat{{ID: "a", Count: 5, Last: 9}, {ID: "b", Count: 1}}
	described := map[string]songDescriptor{"a": {Title: "a"}, "b": {Title: "b"}}
	got := topPlays(stats, described)
	if len(got) != 2 || got[0].Track.Title != "a" || got[0].LastPlayed != 9 || got[1].Playcount != 1 {
		t.Fatalf("%+v", got)
	}
}

// REQ generate request: the genre cap goes only with the genre type (Nomarr
// answers 422 for it with any other type).
func TestGenreCapOnlyWithGenreType(t *testing.T) {
	cfg := enrolledConfig(t)
	cap := 4
	var bodies []map[string]any
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		var b map[string]any
		_ = json.Unmarshal(r.Body, &b)
		bodies = append(bodies, b)
		return jsonResp(200, generateResponse{Status: "no_data"}), nil
	})
	fakeQueue(t)
	u := userConfig{Username: "ann", MaxGenrePlaylists: &cap}
	for _, typ := range []string{"familiar", "genre"} {
		if _, err := generateJob(cfg, job{Kind: "generate", User: u, Type: typ}); err != nil {
			t.Fatal(err)
		}
	}
	if _, set := bodies[0]["max_genre_playlists"]; set {
		t.Fatal("genre cap sent with familiar")
	}
	if bodies[1]["max_genre_playlists"] != float64(4) {
		t.Fatalf("genre call: %v", bodies[1])
	}
}

func sortedKeys(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// REQ jobs: a failed write is returned as an error so the queue retries it;
// an unreadable job is dropped instead of retried forever.
func TestJobFailuresRetryOrDrop(t *testing.T) {
	enrolledConfig(t)
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	subsonicFunc = func(string) (string, error) { return "", errors.New("navidrome busy") }
	raw, _ := json.Marshal(job{Kind: "commit", User: userConfig{Username: "ann"}, Name: "X", IDs: []string{"a"}})
	if _, err := runJob(raw); err == nil {
		t.Fatal("failed write not retried")
	}
	if res, err := runJob([]byte("{")); err != nil || res != "dropped" {
		t.Fatalf("bad payload: %q %v", res, err)
	}
}

// REQ genre cleanup: genre mixes Nomarr no longer returns are deleted, but
// only ones the plugin can tell it wrote. First run (no record): owned
// "Your … Mix" playlists created since the plugin started are swept, while
// older look-alikes, mood mixes and this run's playlists stay. Later runs
// delete only recorded genre names that dropped out. An empty genre answer
// while genre mixes are on deletes nothing (a Nomarr fault, not a change).
func TestGenreCleanupDeletesOnlyOwnStaleMixes(t *testing.T) {
	kv := fakeKV{}
	withKV(t, kv)
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	lists := `[
		{"id":"1","name":"Your Death Metal Mix","owner":"ann","created":"2026-12-18T03:00:20Z"},
		{"id":"2","name":"Your Metal Mix","owner":"ann","created":"2026-12-18T03:00:21Z"},
		{"id":"3","name":"Your Road Trip Mix","owner":"ann","created":"2025-06-01T10:00:00Z"},
		{"id":"4","name":"Happy Mix","owner":"ann","created":"2026-12-18T03:01:00Z"},
		{"id":"5","name":"Discover Weekly","owner":"ann","created":"2026-12-18T03:00:10Z"},
		{"id":"6","name":"Your Power Metal Mix","owner":"bob","created":"2026-12-18T03:00:22Z"}]`
	var deleted []string
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		switch u.Path {
		case "getPlaylists":
			return `{"subsonic-response":{"status":"ok","playlists":{"playlist":` + lists + `}}}`, nil
		case "deletePlaylist":
			if u.Query().Get("u") != "ann" {
				t.Fatalf("deleted as %q", u.Query().Get("u"))
			}
			deleted = append(deleted, u.Query().Get("id"))
		}
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	keep := map[string]bool{"Your Metal Mix": true, "Discover Weekly": true}
	if err := cleanupGenreMixes("ann", true, []string{"Your Metal Mix"}, keep); err != nil {
		t.Fatal(err)
	}
	if strings.Join(deleted, ",") != "1" {
		t.Fatalf("first run deleted %v", deleted)
	}
	if string(kv[genreMixesKeyPrefix+"ann"]) != `["Your Metal Mix"]` {
		t.Fatalf("recorded %s", kv[genreMixesKeyPrefix+"ann"])
	}
	// An empty genre answer while genre mixes are on is not trusted.
	deleted = nil
	_ = cleanupGenreMixes("ann", true, nil, map[string]bool{"Discover Weekly": true})
	if len(deleted) != 0 || string(kv[genreMixesKeyPrefix+"ann"]) != `["Your Metal Mix"]` {
		t.Fatalf("empty answer deleted %v / recorded %s", deleted, kv[genreMixesKeyPrefix+"ann"])
	}
	// Next run: Metal drops out for Rock; the old-looking Road Trip mix is never touched.
	_ = cleanupGenreMixes("ann", true, []string{"Your Rock Mix"}, map[string]bool{"Your Rock Mix": true, "Discover Weekly": true})
	if strings.Join(deleted, ",") != "2" {
		t.Fatalf("second run deleted %v", deleted)
	}
}

// REQ 30 s limit: matching stops after matchBudget and the job queues itself
// with the rest, so a slow server never pushes one call past Navidrome's cap.
// The matched ids carry over and the playlist is written once, by a commit.
func TestWriteJobContinuesInChunks(t *testing.T) {
	enrolledConfig(t)
	clock := time.Unix(0, 0)
	oldNow := nowFunc
	t.Cleanup(func() { nowFunc = oldNow })
	nowFunc = func() time.Time { return clock }
	var chunks []int
	withMatch(t, func(refs []types.SongRef, o host.MatchOptions) ([]*types.Track, error) {
		chunks = append(chunks, len(refs))
		clock = clock.Add(7 * time.Second) // a slow server
		out := make([]*types.Track, len(refs))
		for i, r := range refs {
			out[i] = &types.Track{ID: "id-" + r.Name}
		}
		return out, nil
	})
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	var created []string
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		if u.Path == "createPlaylist" {
			created = append(created, strings.Join(u.Query()["songId"], ","))
		}
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	songs := make([]songDescriptor, 25)
	for i := range songs {
		songs[i] = songDescriptor{Title: fmt.Sprintf("s%02d", i), Artist: "A"}
	}
	q := fakeQueue(t)
	if err := enqueue(job{Kind: "write", User: userConfig{Username: "ann"}, Name: "X", Songs: songs}); err != nil {
		t.Fatal(err)
	}
	if kinds := strings.Join(drain(t, q), ","); kinds != "write,write,commit" {
		t.Fatalf("jobs: %s (chunks %v)", kinds, chunks)
	}
	if len(created) != 1 || strings.Count(created[0], ",") != 24 {
		t.Fatalf("created %v", created)
	}
}

// REQ settings: unticking every playlist type means no playlists of those
// types, the same as unticking every mood; leaving the setting out means all.
// The choice survives the trip through the task queue.
func TestUntickedTypesMeanNone(t *testing.T) {
	enrolledConfig(t)
	oldS := scrobblesFunc
	t.Cleanup(func() { scrobblesFunc = oldS })
	scrobblesFunc = func(string, host.ScrobbleOptions) ([]host.ScrobbleRef, *host.ScrobbleOptions, error) {
		return []host.ScrobbleRef{{MediaFileID: "p1", SubmissionTime: 100}, {MediaFileID: "p1", SubmissionTime: 101}, {MediaFileID: "p1", SubmissionTime: 102}}, nil, nil
	}
	withMatch(t, func(refs []types.SongRef, o host.MatchOptions) ([]*types.Track, error) {
		return []*types.Track{{ID: "p1", Title: "Played", Artist: "A", Album: "X", Duration: 100}}, nil
	})
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		return jsonResp(200, generateResponse{Status: "ok"}), nil
	})
	count := func(kinds []string, kind string) int {
		n := 0
		for _, k := range kinds {
			if k == kind {
				n++
			}
		}
		return n
	}
	for _, tc := range []struct {
		name     string
		types    []string
		generate int
	}{
		{"all unticked", []string{}, 0},
		{"unset", nil, len(allPlaylistTypes)},
		{"two ticked", []string{"familiar", "genre"}, 2},
	} {
		q := fakeQueue(t)
		if err := enqueue(job{Kind: "plays", User: userConfig{Username: "ann", Moods: []string{}, EnabledTypes: tc.types}}); err != nil {
			t.Fatal(err)
		}
		kinds := drain(t, q)
		if got := count(kinds, "generate"); got != tc.generate {
			t.Fatalf("%s: %d generate jobs, want %d (%v)", tc.name, got, tc.generate, kinds)
		}
		if tc.name == "all unticked" && count(kinds, "cleanup") != 0 {
			t.Fatalf("all unticked: a genre cleanup ran (%v)", kinds)
		}
	}
}

// REQ generate request: a single play is enough for personal playlists.
func TestOnePlayIsEnoughForPlaylists(t *testing.T) {
	enrolledConfig(t)
	oldS := scrobblesFunc
	t.Cleanup(func() { scrobblesFunc = oldS })
	scrobblesFunc = func(string, host.ScrobbleOptions) ([]host.ScrobbleRef, *host.ScrobbleOptions, error) {
		return []host.ScrobbleRef{{MediaFileID: "p1", SubmissionTime: nowFunc().Unix()}}, nil, nil
	}
	withMatch(t, func(refs []types.SongRef, o host.MatchOptions) ([]*types.Track, error) {
		return []*types.Track{{ID: "p1", Title: "Played", Artist: "A"}}, nil
	})
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		if strings.HasSuffix(r.URL, "/mood-mix") {
			return jsonResp(404, map[string]string{"detail": "no carrier"}), nil
		}
		return jsonResp(200, generateResponse{Status: "no_data"}), nil
	})
	q := fakeQueue(t)
	if err := enqueue(job{Kind: "plays", User: userConfig{Username: "ann", Moods: []string{"happy"}}, Start: true}); err != nil {
		t.Fatal(err)
	}
	if kinds := strings.Join(drain(t, q), ","); kinds != "plays,describe,generate,generate,generate,generate,generate,mood,seasons" {
		t.Fatalf("jobs: %s", kinds)
	}
}

// REQ generate request: Nomarr refuses a play without a title or artist (422
// for the whole call), so a played track missing either is left out.
func TestUntaggedPlayedTracksLeftOut(t *testing.T) {
	enrolledConfig(t)
	oldS := scrobblesFunc
	t.Cleanup(func() { scrobblesFunc = oldS })
	var page []host.ScrobbleRef
	for _, id := range []string{"ok", "noartist", "notitle"} {
		for i := 0; i < 3; i++ {
			page = append(page, host.ScrobbleRef{MediaFileID: id, SubmissionTime: int64(100 + i)})
		}
	}
	scrobblesFunc = func(string, host.ScrobbleOptions) ([]host.ScrobbleRef, *host.ScrobbleOptions, error) {
		return page, nil, nil
	}
	withMatch(t, func(refs []types.SongRef, o host.MatchOptions) ([]*types.Track, error) {
		out := make([]*types.Track, len(refs))
		for i, r := range refs {
			out[i] = map[string]*types.Track{
				"ok":       {ID: "ok", Title: "T", Artist: "A"},
				"noartist": {ID: "noartist", Title: "T", Artist: " "},
				"notitle":  {ID: "notitle", Title: "", Artist: "A"},
			}[r.ID]
		}
		return out, nil
	})
	var gen generateRequest
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		_ = json.Unmarshal(r.Body, &gen)
		return jsonResp(200, generateResponse{Status: "no_data"}), nil
	})
	q := fakeQueue(t)
	if err := enqueue(job{Kind: "plays", User: userConfig{Username: "ann", Moods: []string{}, EnabledTypes: []string{"familiar"}}, Start: true}); err != nil {
		t.Fatal(err)
	}
	drain(t, q)
	if len(gen.Plays) != 1 || gen.Plays[0].Track.Artist != "A" {
		t.Fatalf("%+v", gen.Plays)
	}
}

// REQ genre cleanup: a stale mix whose delete fails stays recorded, so a
// later run deletes it, and the job fails so the queue retries it.
func TestGenreCleanupRetriesAFailedDelete(t *testing.T) {
	kv := fakeKV{genreMixesKeyPrefix + "ann": []byte(`["Your Jazz Mix"]`)}
	withKV(t, kv)
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	fail := true
	var deleted []string
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		switch u.Path {
		case "getPlaylists":
			return `{"subsonic-response":{"status":"ok","playlists":{"playlist":[
				{"id":"1","name":"Your Jazz Mix · ann","owner":"ann","comment":"` + playlistComment + `"}]}}}`, nil
		case "deletePlaylist":
			if fail {
				return `{"subsonic-response":{"status":"failed","error":{"code":0,"message":"busy"}}}`, nil
			}
			deleted = append(deleted, u.Query().Get("id"))
		}
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	if err := cleanupGenreMixes("ann", true, []string{"Your Rock Mix"}, map[string]bool{"Your Rock Mix": true}); err == nil {
		t.Fatal("want an error so the queue retries")
	}
	if got := string(kv[genreMixesKeyPrefix+"ann"]); got != `["Your Rock Mix","Your Jazz Mix"]` {
		t.Fatalf("recorded %s", got)
	}
	fail = false
	if err := cleanupGenreMixes("ann", true, []string{"Your Rock Mix"}, map[string]bool{"Your Rock Mix": true}); err != nil ||
		strings.Join(deleted, ",") != "1" || string(kv[genreMixesKeyPrefix+"ann"]) != `["Your Rock Mix"]` {
		t.Fatalf("%v deleted %v recorded %s", err, deleted, kv[genreMixesKeyPrefix+"ann"])
	}
}

// REQ min_songs: a playlist is written only with at least min_songs songs
// found in this library; Nomarr checks the count before matching, so the
// plugin checks again after, and a shorter result leaves the old one as it was.
func TestMinSongsHoldsAfterMatching(t *testing.T) {
	enrolledConfig(t)
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	wrote := false
	subsonicFunc = func(uri string) (string, error) {
		wrote = wrote || strings.HasPrefix(uri, "createPlaylist")
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	five := 5
	payload, _ := json.Marshal(job{Kind: "commit", User: userConfig{Username: "ann", MinSongs: &five}, Name: "Hidden Gems",
		IDs: []string{"a", "b"}, MinSongsApply: true})
	if a, err := runJob(payload); err != nil || a != "skipped" || wrote {
		t.Fatalf("%q %v wrote=%t", a, err, wrote)
	}
	// A mood mix asks for max_songs, not min_songs, and is written short.
	payload, _ = json.Marshal(job{Kind: "commit", User: userConfig{Username: "ann", MinSongs: &five}, Name: "Happy Mix", IDs: []string{"a", "b"}})
	if a, err := runJob(payload); err != nil || !wrote {
		t.Fatalf("mood mix: %q %v wrote=%t", a, err, wrote)
	}
}

// REQ playlist ownership: a recorded genre mix name that now belongs to a
// playlist the user made (no plugin comment, made after marking began) is
// never deleted.
func TestGenreCleanupSparesTheUsersOwnPlaylist(t *testing.T) {
	kv := fakeKV{genreMixesKeyPrefix + "ann": []byte(`["Your Jazz Mix"]`)}
	withKV(t, kv)
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	subsonicFunc = func(uri string) (string, error) {
		if strings.HasPrefix(uri, "deletePlaylist") {
			t.Fatalf("deleted the user's playlist: %s", uri)
		}
		return `{"subsonic-response":{"status":"ok","playlists":{"playlist":[
			{"id":"1","name":"Your Jazz Mix","owner":"ann","created":"2027-01-05T10:00:00Z"}]}}}`, nil
	}
	if err := cleanupGenreMixes("ann", true, []string{"Your Rock Mix"}, map[string]bool{"Your Rock Mix": true}); err != nil {
		t.Fatal(err)
	}
}

// REQ task payload: Navidrome refuses a task payload over 1 MB
// (plugins/host_taskqueue.go maxPayloadSize), so a heavy month (5000 mood
// history entries) is parked in the KV store and every queued job stays small.
func TestHeavyHistoryStaysOutOfTheTaskPayload(t *testing.T) {
	enrolledConfig(t)
	stats := make([]playStat, 6000)
	for i := range stats {
		stats[i] = playStat{ID: fmt.Sprintf("%022d", i), Count: 9000 - i, Last: 1797000000, Recent: []int64{1797000000, 1796999000}}
	}
	if err := saveJSON(describeKey("ann"), describeState{Stats: stats}); err != nil {
		t.Fatal(err)
	}
	withMatch(t, func(refs []types.SongRef, o host.MatchOptions) ([]*types.Track, error) {
		out := make([]*types.Track, len(refs))
		for i, r := range refs {
			out[i] = &types.Track{ID: r.ID, Title: "A fairly long track title " + r.ID, Artist: "Some Artist", Album: "Some Album", AlbumArtist: "Some Artist"}
		}
		return out, nil
	})
	oldNow := nowFunc
	t.Cleanup(func() { nowFunc = oldNow })
	clock := time.Unix(0, 0)
	nowFunc = func() time.Time { clock = clock.Add(time.Millisecond); return clock }
	q := fakeQueue(t)
	payload, _ := json.Marshal(job{Kind: "describe", User: userConfig{Username: "ann", EnabledTypes: []string{}}})
	for steps := 0; ; steps++ {
		if _, err := runJob(payload); err != nil {
			t.Fatal(err)
		}
		var j job
		_ = json.Unmarshal((*q)[len(*q)-1], &j)
		if j.Kind != "describe" {
			break
		}
		payload = (*q)[len(*q)-1]
		*q = (*q)[:len(*q)-1]
	}
	// Every job stays small; the seasons job carries the top 200 plays, as
	// a generate job does, which Nomarr caps.
	for _, p := range *q {
		var j job
		_ = json.Unmarshal(p, &j)
		if limit := map[bool]int{true: 64 << 10, false: 4096}[j.Kind == "seasons"]; len(p) > limit {
			t.Fatalf("queued %s payload %d bytes", j.Kind, len(p))
		}
	}
	h, ok, err := loadHistory("ann")
	if err != nil || !ok || len(h) != maxMoodHistory || len(*q) != len(allMoods)+1 {
		t.Fatalf("history %d ok=%t err=%v jobs=%d", len(h), ok, err, len(*q))
	}
}

// REQ credentials: the Bearer key and Access token go only to the Nomarr
// that issued them; a changed nomarr_url needs a new enrolment.
func TestCredentialsStayWithTheirNomarr(t *testing.T) {
	m := map[string]string{"nomarr_url": "https://elsewhere.example.net"}
	withConfig(t, m)
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "nomarr_url changed") {
		t.Fatalf("%v", err)
	}
}

// REQ log hygiene: an error body cut to length never splits a character.
func TestTruncateKeepsCharactersWhole(t *testing.T) {
	if got := truncate([]byte("ab·cd"), 3); got != "ab…" {
		t.Fatalf("%q", got)
	}
}

// seasonsFake answers GET /seasons with the given seasons and records the
// generate requests; subsonic calls go to calls.
func seasonsFake(t *testing.T, seasons []season, songs []songDescriptor) (*[]generateRequest, *[]*url.URL) {
	t.Helper()
	var gens []generateRequest
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		if r.Method == "GET" && strings.HasSuffix(r.URL, "/api/v1/navidrome/seasons") {
			return jsonResp(200, seasonsResponse{Seasons: seasons}), nil
		}
		var g generateRequest
		_ = json.Unmarshal(r.Body, &g)
		gens = append(gens, g)
		if g.PlaylistType != "seasonal" {
			return jsonResp(200, generateResponse{Status: "no_data"}), nil
		}
		label := map[string]string{"christmas": "Christmas", "halloween": "Halloween"}[g.Season]
		return jsonResp(200, generateResponse{Status: "ok", Playlists: []generatedPlaylist{
			{PlaylistType: "seasonal_" + g.Season, PlaylistName: "Your " + label + " Mix", Songs: songs}}}), nil
	})
	withMatch(t, func(refs []types.SongRef, o host.MatchOptions) ([]*types.Track, error) {
		out := make([]*types.Track, len(refs))
		for i, r := range refs {
			out[i] = &types.Track{ID: "id-" + r.Name}
		}
		return out, nil
	})
	var calls []*url.URL
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		calls = append(calls, u)
		switch u.Path {
		case "getPlaylists":
			return `{"subsonic-response":{"status":"ok","playlists":{"playlist":[]}}}`, nil
		case "createPlaylist":
			return `{"subsonic-response":{"status":"ok","playlist":{"id":"new"}}}`, nil
		}
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	return &gens, &calls
}

// REQ #241 in_season: inside a season's window (Nomarr's dates) the user gets
// that season's mix, built by Nomarr from the season's songs and the user's
// plays, written like any playlist and recorded for later removal; a season
// out of its window is not asked for.
func TestSeasonalMixWrittenInItsWindow(t *testing.T) {
	enrolledConfig(t)
	// Seasons in their window at once overlap (Valentine's and Mardi Gras);
	// one with no confirmed songs is not asked for.
	gens, calls := seasonsFake(t, []season{{Season: "valentines", Label: "Valentine's", InSeason: true, Songs: 0},
		{Season: "christmas", Label: "Christmas", InSeason: true, Songs: 40},
		{Season: "halloween", Label: "Halloween", InSeason: false, Songs: 12}}, []songDescriptor{{Title: "Carol", Artist: "A"}})
	q := fakeQueue(t)
	plays := []trackPlay{{Track: playedTrack{Title: "T", Artist: "A"}, Playcount: 3, LastPlayed: 9}}
	if err := enqueue(job{Kind: "seasons", User: userConfig{Username: "ann"}, Plays: plays}); err != nil {
		t.Fatal(err)
	}
	if kinds := strings.Join(drain(t, q), ","); kinds != "seasons,generate,write,commit" {
		t.Fatalf("jobs: %s", kinds)
	}
	if len(*gens) != 1 || (*gens)[0].PlaylistType != "seasonal" || (*gens)[0].Season != "christmas" ||
		len((*gens)[0].Plays) != 1 || (*gens)[0].SeasonalSongs != "" {
		t.Fatalf("%+v", *gens)
	}
	var created string
	for _, c := range *calls {
		if c.Path == "createPlaylist" {
			created = c.Query().Get("name")
		}
	}
	if created != "Your Christmas Mix · ann" {
		t.Fatalf("created %q", created)
	}
	if rec, _ := seasonalMixes("ann"); rec["christmas"] != "Your Christmas Mix" {
		t.Fatalf("record %v", rec)
	}
}

// REQ #241 window closes: when a season ends (or the user's setting is off)
// the plugin deletes that season's mix it wrote, and only a playlist with the
// plugin's comment; a delete that fails stays recorded and is retried.
func TestSeasonalMixDeletedOutOfSeason(t *testing.T) {
	enrolledConfig(t)
	if err := recordSeasonalMix("ann", "christmas", "Your Christmas Mix"); err != nil {
		t.Fatal(err)
	}
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		return jsonResp(200, seasonsResponse{Seasons: []season{{Season: "christmas", Label: "Christmas", InSeason: false}}}), nil
	})
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	fail := true
	var deleted []string
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		switch u.Path {
		case "getPlaylists":
			return `{"subsonic-response":{"status":"ok","playlists":{"playlist":[
				{"id":"1","name":"Your Christmas Mix · ann","owner":"ann","comment":"` + playlistComment + `"}]}}}`, nil
		case "deletePlaylist":
			if fail {
				return `{"subsonic-response":{"status":"failed","error":{"code":0,"message":"busy"}}}`, nil
			}
			deleted = append(deleted, u.Query().Get("id"))
		}
		return `{"subsonic-response":{"status":"ok"}}`, nil
	}
	payload, _ := json.Marshal(job{Kind: "seasons", User: userConfig{Username: "ann"}})
	if _, err := runJob(payload); err == nil {
		t.Fatal("want an error so the queue retries")
	}
	if rec, _ := seasonalMixes("ann"); rec["christmas"] == "" {
		t.Fatal("a failed delete must stay recorded")
	}
	fail = false
	if _, err := runJob(payload); err != nil || strings.Join(deleted, ",") != "1" {
		t.Fatalf("%v deleted %v", err, deleted)
	}
	if rec, _ := seasonalMixes("ann"); len(rec) != 0 {
		t.Fatalf("record %v", rec)
	}
}

// REQ #241 per-user setting: always = seasonal mixes all year and seasonal
// songs allowed in everyday mixes (seasonal_songs "include"); off = no
// seasonal mixes; in_season (default, also for an unknown value) = mixes only
// in the window, seasonal songs left out (Nomarr's default, so not sent).
func TestSeasonalSettingPerUser(t *testing.T) {
	enrolledConfig(t)
	cases := []struct {
		setting, songs string
		generates      int
	}{{"always", "include", 1}, {"off", "", 0}, {"", "", 0}, {"in_season", "", 0}, {"bogus", "", 0}}
	for _, c := range cases {
		u := userConfig{Username: "ann", Seasonal: c.setting}
		if got := seasonalSongs(u); got != c.songs {
			t.Errorf("%q: seasonal_songs %q", c.setting, got)
		}
		seasonsFake(t, []season{{Season: "christmas", Label: "Christmas", InSeason: false, Songs: 4}}, nil)
		q := fakeQueue(t)
		payload, _ := json.Marshal(job{Kind: "seasons", User: u, Plays: []trackPlay{{Track: playedTrack{Title: "T", Artist: "A"}, Playcount: 1}}})
		if _, err := runJob(payload); err != nil {
			t.Fatal(err)
		}
		if len(*q) != c.generates {
			t.Errorf("%q out of season: %d generate jobs", c.setting, len(*q))
		}
	}
	// The everyday request carries the setting.
	var gen generateRequest
	var mood moodRequest
	withSend(t, func(r host.HTTPRequest) (*host.HTTPResponse, error) {
		if strings.HasSuffix(r.URL, "/mood-mix") {
			_ = json.Unmarshal(r.Body, &mood)
			return jsonResp(404, map[string]string{"detail": "none"}), nil
		}
		_ = json.Unmarshal(r.Body, &gen)
		return jsonResp(200, generateResponse{Status: "no_data"}), nil
	})
	cfg, _ := loadConfig()
	always := userConfig{Username: "ann", Seasonal: "always"}
	if _, err := generateJob(cfg, job{User: always, Type: "familiar"}); err != nil || gen.SeasonalSongs != "include" {
		t.Fatalf("%v %+v", err, gen)
	}
	if _, _, err := moodMix(cfg, always, "happy", nil); err != nil || mood.SeasonalSongs != "include" {
		t.Fatalf("%v %+v", err, mood)
	}
}

// REQ #241 with genre cleanup: "Your Christmas Mix" looks like a genre mix,
// but a recorded seasonal mix is never deleted by genre cleanup.
func TestGenreCleanupSparesSeasonalMixes(t *testing.T) {
	kv := fakeKV{}
	withKV(t, kv)
	if err := recordSeasonalMix("ann", "christmas", "Your Christmas Mix"); err != nil {
		t.Fatal(err)
	}
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	subsonicFunc = func(uri string) (string, error) {
		if strings.HasPrefix(uri, "deletePlaylist") {
			t.Fatalf("deleted %s", uri)
		}
		return `{"subsonic-response":{"status":"ok","playlists":{"playlist":[
			{"id":"1","name":"Your Christmas Mix · ann","owner":"ann","comment":"` + playlistComment + `"}]}}}`, nil
	}
	if err := cleanupGenreMixes("ann", true, []string{"Your Rock Mix"}, map[string]bool{"Your Rock Mix": true}); err != nil {
		t.Fatal(err)
	}
}

// REQ retired moods: Nomarr 1.0 dropped danceable and refuses it (422). A
// saved moods list naming it skips it quietly; unset moods never include it.
func TestDanceableIsNeverAskedFor(t *testing.T) {
	if slices.Contains(userMoods(userConfig{Username: "ann"}), "danceable") {
		t.Fatal("unset moods include danceable")
	}
	got := userMoods(userConfig{Username: "ann", Moods: []string{"Danceable", "happy"}})
	if len(got) != 1 || got[0] != "happy" {
		t.Fatalf("saved moods: %v", got)
	}
}

// REQ retired moods: the plugin deletes the "Danceable Mix" it wrote (marked,
// or unmarked from before marking) once per user, never the user's own, and
// records it so later runs skip the job. A failed delete records nothing.
func TestRetiredMoodMixDeletedOnce(t *testing.T) {
	kv := fakeKV{}
	withFreshKV(t, kv)
	old := subsonicFunc
	t.Cleanup(func() { subsonicFunc = old })
	var deleted []string
	failDelete := true
	subsonicFunc = func(uri string) (string, error) {
		u, _ := url.Parse(uri)
		switch u.Path {
		case "getPlaylists":
			return `{"subsonic-response":{"status":"ok","playlists":{"playlist":[
				{"id":"1","name":"Danceable Mix","owner":"ann","created":"2026-12-25T00:00:00Z","comment":"` + playlistComment + `"},
				{"id":"2","name":"Danceable Mix · ann","owner":"ann","created":"2026-12-20T00:00:00Z"},
				{"id":"3","name":"Danceable Mix","owner":"ann","created":"2026-12-25T00:00:00Z"},
				{"id":"4","name":"Happy Mix","owner":"ann","created":"2026-12-25T00:00:00Z","comment":"` + playlistComment + `"}]}}}`, nil
		case "deletePlaylist":
			if failDelete {
				return "", errors.New("down")
			}
			deleted = append(deleted, u.Query().Get("id"))
			return `{"subsonic-response":{"status":"ok"}}`, nil
		}
		t.Fatalf("unexpected call %s", u.Path)
		return "", nil
	}
	if err := retiredMoodsJob("ann"); err == nil || retiredMoodsDone("ann") {
		t.Fatalf("failed delete: err %v, recorded %v", err, retiredMoodsDone("ann"))
	}
	failDelete = false
	if err := retiredMoodsJob("ann"); err != nil || !retiredMoodsDone("ann") {
		t.Fatalf("delete: %v", err)
	}
	if strings.Join(deleted, ",") != "1,2" {
		t.Fatalf("deleted %v, want the marked one and the pre-marking one", deleted)
	}
}

// REQ release: the GitHub release job refuses a tag whose version differs
// from manifest.json or main.go's pluginVersion (0.17.0 shipped a stale
// pluginVersion), so the two are kept equal here. GitHub's Build job adds a
// "-<commit>" suffix to manifest.json before packaging; that is allowed.
func TestVersionsAgree(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct{ Version string }
	err = json.Unmarshal(raw, &m)
	if err != nil || (m.Version != pluginVersion && !strings.HasPrefix(m.Version, pluginVersion+"-")) {
		t.Fatalf("manifest.json version %q, pluginVersion %q (%v)", m.Version, pluginVersion, err)
	}
}

// REQ secrets: the settings page never shows the enrolment code in plain text;
// Navidrome masks a field whose uiSchema control has format "password".
func TestEnrolmentCodeIsMasked(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Config struct {
			UISchema struct {
				Elements []struct {
					Scope   string
					Options struct{ Format string }
				}
			} `json:"uiSchema"`
		}
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, e := range m.Config.UISchema.Elements {
		if e.Scope == "#/properties/enrolment_code" {
			if e.Options.Format != "password" {
				t.Fatalf("enrolment_code control has format %q, want password", e.Options.Format)
			}
			return
		}
	}
	t.Fatal("no enrolment_code control in the uiSchema")
}

func mustSchedule(t *testing.T, clock, zone, freq, day string) playlistSchedule {
	t.Helper()
	s, err := parseSchedule(clock, zone, freq, day)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// REQ schedule: the run is set as a time and a time zone (empty = UTC), and
// fires at that local time whatever the server's clock: 03:00 in Guam is
// 17:00 UTC; New York follows daylight saving (08:00 UTC in January, 07:00
// in July); India's half-hour offset fires at minute 30.
func TestScheduleFollowsTheTimeZone(t *testing.T) {
	for _, c := range []struct {
		zone, cron string
		fire       time.Time
	}{
		{"Pacific/Guam", "0 * * * *", time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)},
		{"America/New_York", "0 * * * *", time.Date(2027, 1, 10, 8, 0, 0, 0, time.UTC)},
		{"America/New_York", "0 * * * *", time.Date(2027, 7, 10, 7, 0, 0, 0, time.UTC)},
		{"Asia/Kolkata", "30 * * * *", time.Date(2027, 1, 10, 21, 30, 0, 0, time.UTC)},
		{"", "0 * * * *", time.Date(2027, 1, 10, 3, 0, 0, 0, time.UTC)},
	} {
		s := mustSchedule(t, "03:00", c.zone, "", "")
		if got := s.cron(c.fire); got != c.cron {
			t.Errorf("%s: cron %q, want %q", c.zone, got, c.cron)
		}
		if kind, _ := s.fireKind(c.fire); kind != "full" {
			t.Errorf("%s: fire at %s is %q, want full", c.zone, c.fire, kind)
		}
		if kind, _ := s.fireKind(c.fire.Add(-time.Hour)); kind != "" {
			t.Errorf("%s: the hour before ran %q", c.zone, kind)
		}
	}
	for _, bad := range [][4]string{{"3am", "", "", ""}, {"24:00", "", "", ""}, {"03:00", "Guam Time", "", ""},
		{"03:00", "", "monthly", ""}, {"03:00", "", "weekly", ""}} {
		if _, err := parseSchedule(bad[0], bad[1], bad[2], bad[3]); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

// REQ schedule: weekly runs on the set day counted in the chosen zone
// (Monday 03:00 in Guam is Sunday 17:00 UTC); the other days check only the
// seasonal mixes, so a holiday mix still appears and goes with its window.
func TestWeeklyRunsOnTheLocalDay(t *testing.T) {
	s := mustSchedule(t, "03:00", "Pacific/Guam", "weekly", "Monday")
	sunday17z := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC) // Monday 03:00 in Guam
	if kind, day := s.fireKind(sunday17z); kind != "full" || day != "2026-12-28" {
		t.Fatalf("Monday in Guam: %q %s", kind, day)
	}
	if kind, _ := s.fireKind(sunday17z.Add(24 * time.Hour)); kind != "seasons" {
		t.Fatalf("Tuesday in Guam: %q, want seasons", kind)
	}
}

// REQ schedule: a run is not lost because the job queue is missing (its file
// was locked at start): the run makes the queue. While that fails too, the day
// is not marked as run.
func TestRunMakesAMissingQueue(t *testing.T) {
	withConfig(t, map[string]string{"nomarr_url": "https://nomarr.example.org/", "pp_schedule_time": "03:00",
		"pp_time_zone": "Pacific/Guam", "users": `[{"username":"ann"}]`})
	oldNow, oldEnq, oldCreate := nowFunc, enqueueFunc, createQueueFunc
	t.Cleanup(func() { nowFunc, enqueueFunc, createQueueFunc = oldNow, oldEnq, oldCreate })
	nowFunc = func() time.Time { return time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC) }
	made, locked, queued := false, true, 0
	createQueueFunc = func(string, host.QueueConfig) error {
		if locked {
			return errors.New("creating queue: database is locked")
		}
		made = true
		return nil
	}
	enqueueFunc = func(name string, _ []byte) (string, error) {
		if !made {
			return "", fmt.Errorf("queue %q does not exist", name)
		}
		queued++
		return "id", nil
	}
	if err := onScheduleFire(); err == nil {
		t.Fatal("a run that queued nothing reported success")
	}
	locked = false
	if err := onScheduleFire(); err != nil || queued != 1 {
		t.Fatalf("queued %d jobs (%v), want 1", queued, err)
	}
}

// REQ schedule: each local day runs once, even when daylight saving repeats
// the hour; a seasons-only day reads the plays but asks only for the seasons.
func TestScheduleFireRunsOncePerDay(t *testing.T) {
	cfg := map[string]string{"nomarr_url": "https://nomarr.example.org/", "pp_schedule_time": "03:00",
		"pp_time_zone": "Pacific/Guam", "pp_frequency": "weekly", "pp_weekday": "monday", "users": `[{"username":"ann"}]`}
	withConfig(t, cfg)
	q := fakeQueue(t)
	oldNow := nowFunc
	t.Cleanup(func() { nowFunc = oldNow })
	nowFunc = func() time.Time { return time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC) } // Tuesday 03:00 Guam
	for range 2 {
		if err := onScheduleFire(); err != nil {
			t.Fatal(err)
		}
	}
	if len(*q) != 1 {
		t.Fatalf("queued %d jobs, want one plays job", len(*q))
	}
	var j job
	_ = json.Unmarshal((*q)[0], &j)
	if j.Kind != "plays" || !j.SeasonsOnly {
		t.Fatalf("job %+v, want a seasons-only plays job", j)
	}
}
