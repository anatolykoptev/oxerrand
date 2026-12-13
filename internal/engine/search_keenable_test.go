package engine

// Keenable parser and request tests. Fixtures are real public-endpoint
// responses captured 2026-11-14 for "git rebase vs git merge" and
// "как работает фотосинтез", trimmed to 3-4 hits with snippets cut (one hit
// per file keeps a 2500-char snippet to exercise the cap).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/anatolykoptev/go-engine/websearch"
)

func TestParseKeenableJSON_English(t *testing.T) {
	got, err := parseKeenableJSON(readFixture(t, "keenable_en.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d results, want 4", len(got))
	}
	if got[0].URL != "https://atlassian.com/git/tutorials/merging-vs-rebasing" ||
		got[0].Title != "Merging vs. Rebasing | Atlassian Git Tutorial" {
		t.Errorf("first = %+v", got[0])
	}
	if got[0].Content == "" {
		t.Error("description is empty in the API response; content must fall back to snippet")
	}
	if got[3].Title != "Git Rebase vs. Merge: Which to Use? | Built In" {
		t.Errorf("fourth title = %q", got[3].Title)
	}
	for i, r := range got {
		if r.Metadata["engine"] != "keenable" {
			t.Errorf("result %d engine = %q", i, r.Metadata["engine"])
		}
	}
}

func TestParseKeenableJSON_Russian(t *testing.T) {
	got, err := parseKeenableJSON(readFixture(t, "keenable_ru.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d results, want 3", len(got))
	}
	if got[0].Title != "Что такое фотосинтез: как он происходит и почему так важен" {
		t.Errorf("first title = %q", got[0].Title)
	}
	if got[2].URL != "https://ru.wikipedia.org/wiki/%D0%A4%D0%BE%D1%82%D0%BE%D1%81%D0%B8%D0%BD%D1%82%D0%B5%D0%B7" {
		t.Errorf("third URL = %q", got[2].URL)
	}
}

// TestParseKeenableJSON_SnippetCapped: the real snippet is page text; Content
// must stay within keenableSnippetMaxRunes and must not cut a multi-byte rune.
func TestParseKeenableJSON_SnippetCapped(t *testing.T) {
	for _, name := range []string{"keenable_en.json", "keenable_ru.json"} {
		got, err := parseKeenableJSON(readFixture(t, name))
		if err != nil {
			t.Fatal(err)
		}
		capped := 0
		for _, r := range got {
			n := len([]rune(r.Content))
			if n > keenableSnippetMaxRunes {
				t.Errorf("%s: content has %d runes, cap is %d", name, n, keenableSnippetMaxRunes)
			}
			if n == keenableSnippetMaxRunes {
				capped++
			}
			if strings.ContainsRune(r.Content, '�') {
				t.Errorf("%s: content contains a broken rune", name)
			}
		}
		if capped != 1 {
			t.Errorf("%s: %d results hit the cap, want exactly the one long fixture snippet", name, capped)
		}
	}
}

func TestParseKeenableJSON_SkipsUnusableHits(t *testing.T) {
	body := `{"results":[
		{"title":"ok","url":"https://a.example/x","description":"d","snippet":"s"},
		{"title":"","url":"https://b.example/x"},
		{"title":"no url"},
		{"title":"ftp","url":"ftp://c.example/x"}]}`
	got, err := parseKeenableJSON([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].URL != "https://a.example/x" || got[0].Content != "d" {
		t.Fatalf("got %+v; want only the first hit, with description preferred over snippet", got)
	}
}

func TestParseKeenableJSON_Malformed(t *testing.T) {
	for name, body := range map[string]string{
		"not json":           `<html>502 Bad Gateway</html>`,
		"truncated":          `{"results":[{"title":"a","url":`,
		"error object":       `{"error":"Missing app identifier","code":"missing_app_title"}`,
		"results wrong type": `{"results":"none"}`,
		"empty body":         ``,
	} {
		if _, err := parseKeenableJSON([]byte(body)); err == nil {
			t.Errorf("%s: want an error, got nil", name)
		}
	}
	if got, err := parseKeenableJSON([]byte(`{"results":[]}`)); err != nil || len(got) != 0 {
		t.Errorf("empty results array: got %v, %v; want empty and no error", got, err)
	}
}

func TestSearchKeenableDirect_RequestShape(t *testing.T) {
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return readFixture(t, "keenable_en.json"), http.StatusOK }}
	got, err := searchKeenableDirect(context.Background(), d, "git rebase vs git merge")
	if err != nil || len(got) != 4 {
		t.Fatalf("got %d, err %v", len(got), err)
	}
	c := d.only(t)
	if c.method != http.MethodPost || c.url != "https://api.keenable.ai/v1/search/public" {
		t.Errorf("request = %s %s", c.method, c.url)
	}
	if c.headers["x-keenable-title"] == "" {
		t.Error("x-keenable-title header missing: the public endpoint answers 400 without it")
	}
	var sent map[string]string
	if err := json.Unmarshal(c.body, &sent); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if sent["query"] != "git rebase vs git merge" || sent["mode"] != "pro" {
		t.Errorf("body = %v", sent)
	}
}

func TestSearchKeenableDirect_Statuses(t *testing.T) {
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return []byte(`{"error":"x"}`), http.StatusBadRequest }}
	if _, err := searchKeenableDirect(context.Background(), d, "q"); err == nil {
		t.Error("status 400 must be an error")
	}
	d = &extraFakeDoer{respond: func(string) ([]byte, int) { return nil, http.StatusTooManyRequests }}
	_, err := searchKeenableDirect(context.Background(), d, "q")
	var rl *websearch.ErrRateLimited
	if !errors.As(err, &rl) {
		t.Errorf("status 429: err = %v, want *ErrRateLimited", err)
	}
	d = &extraFakeDoer{respond: func(string) ([]byte, int) { return []byte("not json"), http.StatusOK }}
	if _, err := searchKeenableDirect(context.Background(), d, "q"); err == nil {
		t.Error("200 with a non-JSON body must be an error")
	}
	_ = io.EOF
}

func TestSearchKeenableDirect_OversizedBodyIsFailure(t *testing.T) {
	valid := readFixture(t, "keenable_en.json")
	// Trailing whitespace keeps the JSON valid, so only the size cap can reject it.
	big := append(append([]byte{}, valid...), bytes.Repeat([]byte(" "), keenableMaxBodyBytes)...)
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return big, http.StatusOK }}
	got, err := searchKeenableDirect(context.Background(), d, "q")
	if err == nil {
		t.Fatalf("oversized body (%d bytes) parsed into %d results; want an error", len(big), len(got))
	}
}
