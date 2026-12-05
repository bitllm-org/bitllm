package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDescribeShare(t *testing.T) {
	now := time.Date(2026, 12, 1, 16, 7, 0, 0, time.Local)
	start := now.Add(-(2*time.Hour + 5*time.Minute)).Unix()
	var closed shareReply
	json.Unmarshal([]byte(`{"on":false,"upstream":true,"changed":true,"last":{},"closed":{"start":`+itoa(start)+`,"end":`+itoa(now.Unix())+
		`,"seconds":7500,"jobs":12,"nodes":3,"owners":2,"prompt_tokens":4512,"completion_tokens":9876,"credits":11004,`+
		`"busiest":[{"node":"12D3KooWAbcdefghijklmnop","credits":8000},{"node":"12D3KooWQrst","credits":3004}]}}`), &closed)
	for _, c := range []struct {
		name, sub string
		v         shareReply
		want      []string
	}{
		{"off", "off", closed, []string{
			"Sharing is off. Peers' requests are refused from now on",
			"This session (14:02 to 16:07, 2h 5m): 12 jobs for 3 nodes (2 owners),\n4,512 tokens in and 9,876 out, 11,004 credits.",
			"Busiest: 12D3KooWAbcdef… (8,000 credits), 12D3KooWQrst (3,004 credits)",
			"What they will be worth is not decided yet.",
		}},
		{"on", "on", shareReply{On: true, Upstream: true, Changed: true}, []string{"Sharing is on. The network lists your models again"}},
		{"status, on", "", shareReply{On: true, Upstream: true, Session: &shareSession{Start: start, Seconds: 7500, Jobs: 1, Nodes: 1, Owners: 1, Prompt: 40, Completion: 10, Credits: 20}},
			[]string{"Sharing is on, since 14:02.", "This session so far (14:02 to 16:07, 2h 5m): 1 job for 1 node (1 owner),\n40 tokens in and 10 out, 20 credits."}},
		{"status, off", "", shareReply{Upstream: true, Last: &shareSession{Start: start, End: now.Unix(), Seconds: 7500}},
			[]string{"Sharing is off. Share again with: bitllm share on", "The last session (14:02 to 16:07, 2h 5m): no node used it."}},
		{"already on", "on", shareReply{On: true, Upstream: true, Session: &shareSession{Start: start}}, []string{"Sharing was already on."}},
		{"no model to share", "", shareReply{}, []string{"This node shares no model"}},
	} {
		got := describeShare(c.sub, c.v, now)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: missing %q in\n%s", c.name, w, got)
			}
		}
	}
}

func TestShareFormats(t *testing.T) {
	for _, c := range []struct {
		got, want string
	}{
		{span(59), "0m"}, {span(45 * 60), "45m"}, {span(2 * 3600), "2h"}, {span(2*3600 + 5*60), "2h 5m"},
		{span(3*86400 + 4*3600), "3d 4h"}, {span(2 * 86400), "2d"},
		{commas(0), "0"}, {commas(999), "999"}, {commas(1000), "1,000"}, {commas(1234567), "1,234,567"}, {commas(-4512), "-4,512"},
		{plural(1, "job"), "1 job"}, {plural(1200, "job"), "1,200 jobs"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	now := time.Date(2026, 12, 1, 16, 7, 0, 0, time.Local)
	if got := clock(now.AddDate(0, 0, -1).Unix(), now); got != "Nov 30 16:07" {
		t.Errorf("yesterday: %q", got)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
