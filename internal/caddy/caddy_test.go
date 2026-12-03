package caddy

import (
	"encoding/json"
	"testing"
)

func TestBuild(t *testing.T) {
	b, err := Build([]Route{
		{Hosts: []string{"blog.example.com"}, Upstream: "blog-prod-1:8080"},
		{Hosts: []string{"dev.blog.example.com"}, Upstream: "blog-dev-1:8080", BasicUser: "team", BasicHash: "$2a$10$x"},
		{Hosts: []string{TailnetHost("wiki")}, Upstream: "wiki-prod-1:3000", Tailnet: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Admin struct{ Listen string }
		Apps  struct {
			HTTP struct {
				Servers map[string]struct {
					Listen []string
					Routes []struct {
						Match  []struct{ Host []string }
						Handle []map[string]any
					}
					AutomaticHTTPS *struct{ Disable bool } `json:"automatic_https"`
				}
			} `json:"http"`
		}
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Admin.Listen != "localhost:2019" {
		t.Errorf("admin must stay on localhost, got %q", cfg.Admin.Listen)
	}
	pub := cfg.Apps.HTTP.Servers["public"]
	if len(pub.Listen) != 1 || pub.Listen[0] != ":443" {
		t.Errorf("public listen = %v (must be :443 only so Caddy adds HTTP redirects)", pub.Listen)
	}
	if len(pub.Routes) != 2 {
		t.Fatalf("public routes = %d", len(pub.Routes))
	}
	// Sorted by host: blog.example.com first, then dev.blog.example.com with auth.
	if h := pub.Routes[1].Handle[0]["handler"]; h != "authentication" {
		t.Errorf("dev route should start with authentication, got %v", h)
	}
	ts := cfg.Apps.HTTP.Servers["tailnet"]
	if len(ts.Routes) != 1 || ts.Routes[0].Match[0].Host[0] != "wiki.*.ts.net" {
		t.Errorf("tailnet routes = %+v", ts.Routes)
	}
	if ts.AutomaticHTTPS == nil || !ts.AutomaticHTTPS.Disable {
		t.Error("tailnet server must not use automatic HTTPS")
	}
}

func TestBuildEmpty(t *testing.T) {
	b, err := Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(b) {
		t.Fatal("invalid JSON")
	}
}
