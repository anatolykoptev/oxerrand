package engine

import "testing"

func TestDomainFilterKeywordPornhub(t *testing.T) {
	f := NewDomainFilter([]string{"pornhub.com"}, "pornhub")
	if f == nil {
		t.Fatal("filter is nil")
	}
	for _, host := range []string{"pornhub.run", "en-pornhub.com", "pornhubpremium.com", "pornhubxxx.com", "www.pornhub.com"} {
		if !f.Match(host) {
			t.Errorf("expected %s to match", host)
		}
	}
	for _, host := range []string{"example.com", "en.wikipedia.org", "mashable.com", "wired.com", "pornic.com"} {
		if f.Match(host) {
			t.Errorf("did not expect %s to match", host)
		}
	}
}
