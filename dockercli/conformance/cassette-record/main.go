// Command cassette-record records a real engine's answers into a cassette:
//
//	go run ./conformance/cassette-record ~/.micropod/hvf/run/docker.sock out.json
//
// It prints the DOCKER_HOST to point a docker client at, and writes the
// cassette when interrupted. Development only; never shipped. Use it only
// against an engine you may use: everything the client does goes through.
//
//	go run ./conformance/cassette-record sanitize in.json out.json [from=to ...]
//
// makes a recording fit to commit: every time in it moved back to the
// conformance suite's 2019 epoch (by whole days, so durations stay), and
// each from=to replaced (a home directory, a host name).
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/castlemilk/micropod/dockercli/internal/cassette"
)

func main() {
	if len(os.Args) >= 4 && os.Args[1] == "sanitize" {
		if err := sanitize(os.Args[2], os.Args[3], os.Args[4:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: cassette-record <engine socket> <cassette.json>\n"+
			"       cassette-record sanitize <in.json> <out.json> [from=to ...]")
		os.Exit(2)
	}
	r, err := cassette.Record(os.Args[1], "recorded by cassette-record")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(r.Host)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	if err := r.Stop().Save(os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// epoch is the conformance suite's: the fake engine's world dates from it.
var epoch = time.Date(2019, 6, 1, 0, 0, 0, 0, time.UTC)

var (
	rfc3339  = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
	unixSecs = regexp.MustCompile(`"(Created|time|LastTagTime)":\s*(\d{10})\b`)
	unixNano = regexp.MustCompile(`"timeNano":\s*(\d{19})\b`)
)

func sanitize(in, out string, replaces []string) error {
	c, err := cassette.Load(in)
	if err != nil {
		return err
	}
	// The shift: the first time recorded, moved to the epoch's day.
	var first time.Time
	for _, it := range c.Interactions {
		for _, m := range rfc3339.FindAllString(string(it.Body)+it.Text, -1) {
			if t, err := time.Parse(time.RFC3339Nano, m); err == nil && t.Year() > 2000 && (first.IsZero() || t.Before(first)) {
				first = t
			}
		}
	}
	days := first.Sub(epoch) / (24 * time.Hour)
	shift := time.Duration(days) * 24 * time.Hour
	fix := func(s string) string {
		s = rfc3339.ReplaceAllStringFunc(s, func(m string) string {
			t, err := time.Parse(time.RFC3339Nano, m)
			if err != nil || t.Year() < 2000 {
				return m
			}
			return t.Add(-shift).Format(time.RFC3339Nano)
		})
		s = unixSecs.ReplaceAllStringFunc(s, func(m string) string {
			sub := unixSecs.FindStringSubmatch(m)
			n, _ := strconv.ParseInt(sub[2], 10, 64)
			return fmt.Sprintf(`"%s":%d`, sub[1], n-int64(shift.Seconds()))
		})
		s = unixNano.ReplaceAllStringFunc(s, func(m string) string {
			n, _ := strconv.ParseInt(unixNano.FindStringSubmatch(m)[1], 10, 64)
			return fmt.Sprintf(`"timeNano":%d`, n-shift.Nanoseconds())
		})
		for _, r := range replaces {
			from, to, _ := strings.Cut(r, "=")
			s = strings.ReplaceAll(s, from, to)
		}
		return s
	}
	for i := range c.Interactions {
		it := &c.Interactions[i]
		if len(it.Body) > 0 {
			body := fix(string(it.Body))
			if !json.Valid([]byte(body)) {
				return fmt.Errorf("%s %s: the body is no longer JSON", it.Method, it.Path)
			}
			it.Body = json.RawMessage(body)
		}
		it.Text = fix(it.Text)
		it.Path = fix(it.Path)
		it.Query = fix(it.Query)
		for k, v := range it.Headers {
			it.Headers[k] = fix(v)
		}
	}
	// A client that pings with GET (Micropod's identity check) finds the
	// answer the recording's HEAD got.
	hasGet := false
	var head *cassette.Interaction
	for i := range c.Interactions {
		it := &c.Interactions[i]
		if it.Path == "/_ping" {
			if it.Method == "GET" {
				hasGet = true
			} else if it.Method == "HEAD" {
				head = it
			}
		}
	}
	if head != nil && !hasGet {
		get := *head
		get.Method, get.Text = "GET", "OK"
		c.Interactions = append([]cassette.Interaction{get}, c.Interactions...)
	}
	c.Name = "recorded from a Micropod engine; times moved to the suite's 2019 epoch"
	return c.Save(out)
}
