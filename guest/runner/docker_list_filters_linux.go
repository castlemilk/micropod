package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The `docker ps` filters past label, name, id, status, ancestor and network,
// as dockerd applies them: exited=CODE, health=starting|healthy|unhealthy|
// none, volume=NAME|DESTINATION, before= and since= a container (by its
// creation), publish= and expose= a port, range or port/protocol (the
// published side and the container side), and is-task (this engine runs no
// swarm task, so is-task=true matches none).
type dockerListFilters struct {
	exited          []int32
	health          []string
	volume          []string
	before, since   time.Time
	publish, expose map[string]bool
	tasksOnly       bool
}

// parseListFilters takes these filters out of filters.
func (s *dockerEngine) parseListFilters(ctx context.Context, filters map[string][]string) (dockerListFilters, error) {
	var f dockerListFilters
	for _, v := range filters["exited"] {
		code, err := strconv.ParseInt(v, 10, 32)
		if err != nil {
			return f, fail(http.StatusBadRequest, "invalid filter 'exited="+v+"'")
		}
		f.exited = append(f.exited, int32(code))
	}
	for _, v := range filters["health"] {
		switch v {
		case "starting", "healthy", "unhealthy", "none":
			f.health = append(f.health, v)
		default:
			return f, fail(http.StatusBadRequest, "Unrecognised filter value for health: "+v)
		}
	}
	f.volume = filters["volume"]
	for key, into := range map[string]*time.Time{"before": &f.before, "since": &f.since} {
		for _, v := range filters[key] {
			c, err := s.lookupFor(ctx, v)
			if err != nil {
				return f, err
			}
			*into = c.Created
		}
	}
	for key, into := range map[string]*map[string]bool{"publish": &f.publish, "expose": &f.expose} {
		for _, v := range filters[key] {
			ports, err := dockerFilterPorts(v)
			if err != nil {
				return f, fail(http.StatusBadRequest, fmt.Sprintf("invalid filter '%s=%s': %v", key, v, err))
			}
			if *into == nil {
				*into = map[string]bool{}
			}
			for _, p := range ports {
				(*into)[p] = true
			}
		}
	}
	for _, v := range filters["is-task"] {
		task, err := strconv.ParseBool(v)
		if err != nil {
			return f, fail(http.StatusBadRequest, "invalid filter 'is-task="+v+"'")
		}
		f.tasksOnly = f.tasksOnly || task
	}
	for _, k := range []string{"exited", "health", "volume", "before", "since", "publish", "expose", "is-task"} {
		delete(filters, k)
	}
	return f, nil
}

// dockerFilterPorts is "80", "80/udp" or "8000-8002/tcp" as port/proto keys.
func dockerFilterPorts(v string) ([]string, error) {
	ports, proto, _ := strings.Cut(v, "/")
	if proto == "" {
		proto = "tcp"
	}
	lo, hi, isRange := strings.Cut(ports, "-")
	start, err := strconv.ParseUint(lo, 10, 16)
	if err != nil {
		return nil, err
	}
	end := start
	if isRange {
		if end, err = strconv.ParseUint(hi, 10, 16); err != nil || end < start || end-start > 65535 {
			return nil, fmt.Errorf("invalid port range")
		}
	}
	var out []string
	for p := start; p <= end; p++ {
		out = append(out, strconv.FormatUint(p, 10)+"/"+proto)
	}
	return out, nil
}

// matches reports whether c passes the filters. Call with s.mu held.
func (f dockerListFilters) matches(c *dockerContainer) bool {
	if f.tasksOnly {
		return false
	}
	if len(f.exited) > 0 && (c.dockerStatus() != "exited" || !slices.Contains(f.exited, c.Exit)) {
		return false
	}
	if len(f.health) > 0 {
		status := "none"
		if c.Health != nil && c.Health.Status != "" {
			status = c.Health.Status
		}
		if !slices.Contains(f.health, status) {
			return false
		}
	}
	if len(f.volume) > 0 {
		// A volume c uses, as a removal finds it in use (volumeRefs), or
		// any mount's destination.
		mounts, _ := c.Config.mounts()
		if !slices.ContainsFunc(c.volumeRefs(), func(name string) bool { return slices.Contains(f.volume, name) }) &&
			!slices.ContainsFunc(mounts, func(m dockerMount) bool { return slices.Contains(f.volume, m.Target) }) {
			return false
		}
	}
	if !f.before.IsZero() && !c.Created.Before(f.before) || !f.since.IsZero() && !c.Created.After(f.since) {
		return false
	}
	if f.publish != nil || f.expose != nil {
		found := false
		for _, p := range c.effectivePorts().summary() {
			if f.publish[fmt.Sprintf("%d/%s", p.PublicPort, p.Type)] && p.PublicPort != 0 || f.expose[fmt.Sprintf("%d/%s", p.PrivatePort, p.Type)] {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}
