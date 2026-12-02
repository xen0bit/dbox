package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/decide"
)

// openDecider builds the decision model from a spec:
//
//	d1             in-process d1-2B, native span reads (default)
//	d1-enum        in-process d1-2B, span reads rewritten as choices
//	URL            a /v1/systemone server (llama.cpp), span reads as choices
//	split:URL      choices and nouls from the server, span reads from d1-2B
func openDecider(ctx context.Context, spec string) (decide.Model, error) {
	local := func() (*decide.D1, error) {
		d := &decide.D1{Opts: decide.Options()}
		_, err := d.Open(ctx)
		return d, err
	}
	remote := func(u string) *decide.SystemOne {
		return &decide.SystemOne{URL: u, HTTP: &http.Client{Timeout: 5 * time.Minute}}
	}
	switch {
	case spec == "" || spec == "d1":
		return local()
	case spec == "d1-enum":
		d, err := local()
		if err != nil {
			return nil, err
		}
		return &decide.Enum{Inner: d}, nil
	case strings.HasPrefix(spec, "split:"):
		d, err := local()
		if err != nil {
			return nil, err
		}
		return &decide.Split{Native: remote(strings.TrimPrefix(spec, "split:")), Spans: d}, nil
	case strings.HasPrefix(spec, "http"):
		return &decide.Enum{Inner: remote(spec)}, nil
	}
	return nil, fmt.Errorf("unknown --decide %q (d1, d1-enum, URL, split:URL)", spec)
}
