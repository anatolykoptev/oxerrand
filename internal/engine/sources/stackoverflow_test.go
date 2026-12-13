package sources

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

func TestSearchStackExchangeUsesSiteParameter(t *testing.T) {
	var gotSites []string
	useTransport(t, func(req *http.Request) *http.Response {
		site := req.URL.Query().Get("site")
		gotSites = append(gotSites, site)

		host := ""
		switch site {
		case "stackoverflow":
			host = "stackoverflow.com"
		case "askubuntu":
			host = "askubuntu.com"
		default:
			return ghResp(http.StatusBadRequest, `{}`, nil)
		}
		body := fmt.Sprintf(`{"items":[{"title":"%s fixture","link":"https://%s/questions/1/fixture","score":7,"answer_count":2,"tags":["go"],"is_answered":true}],"quota_remaining":99}`, site, host)
		return ghResp(http.StatusOK, body, nil)
	})

	soResults, err := SearchStackOverflow(context.Background(), "fixture")
	if err != nil {
		t.Fatalf("SearchStackOverflow: %v", err)
	}
	auResults, err := SearchAskUbuntu(context.Background(), "fixture")
	if err != nil {
		t.Fatalf("SearchAskUbuntu: %v", err)
	}

	if len(gotSites) != 2 || gotSites[0] != "stackoverflow" || gotSites[1] != "askubuntu" {
		t.Fatalf("site parameters = %v, want [stackoverflow askubuntu]", gotSites)
	}
	if len(soResults) != 1 || soResults[0].URL != "https://stackoverflow.com/questions/1/fixture" {
		t.Fatalf("stackoverflow results = %+v", soResults)
	}
	if len(auResults) != 1 || auResults[0].URL != "https://askubuntu.com/questions/1/fixture" {
		t.Fatalf("askubuntu results = %+v", auResults)
	}
}

func TestSearchSuperUser_UsesSuperuserSite(t *testing.T) {
	gotSites := ""
	useTransport(t, func(req *http.Request) *http.Response {
		site := req.URL.Query().Get("site")
		if gotSites == "" {
			gotSites = site
		}
		if site != "superuser" {
			return ghResp(http.StatusBadRequest, `{}`, nil)
		}
		body := `{"items":[{"title":"superuser fixture","link":"https://superuser.com/questions/1/fixture","score":7,"answer_count":2,"tags":["go"],"is_answered":true}],"quota_remaining":99}`
		return ghResp(http.StatusOK, body, nil)
	})

	results, err := SearchSuperUser(context.Background(), "fixture")
	if err != nil {
		t.Fatalf("SearchSuperUser: %v", err)
	}
	if gotSites != "superuser" {
		t.Fatalf("site parameter = %q, want %q", gotSites, "superuser")
	}
	if len(results) != 1 || results[0].URL != "https://superuser.com/questions/1/fixture" {
		t.Fatalf("superuser results = %+v", results)
	}
}
