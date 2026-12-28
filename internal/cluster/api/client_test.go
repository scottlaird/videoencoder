package api

import (
	"net/url"
	"testing"
)

func TestClientURL(t *testing.T) {
	c := &Client{Base: &url.URL{Scheme: "https", Host: "master:8443"}}
	for path, want := range map[string]string{
		PathGoals:                 "https://master:8443/v1/goals",
		PathGoals + "?state=live": "https://master:8443/v1/goals?state=live",
		PathGoals + "/a/events":   "https://master:8443/v1/goals/a/events",
	} {
		if got := c.url(path); got != want {
			t.Errorf("url(%q) = %q, want %q", path, got, want)
		}
	}
}
