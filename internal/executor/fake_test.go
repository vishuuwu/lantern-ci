package executor

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

type fakeContainer struct {
	id, name string
	cfg      *container.Config
	host     *container.HostConfig
	state    container.State
	created  int64
}

type fakeStream struct {
	msgs chan events.Message
	errs chan error
}

func newFakeStream() fakeStream {
	return fakeStream{msgs: make(chan events.Message), errs: make(chan error, 1)}
}

// fakeDocker is an in-memory dockerAPI with failure injection.
type fakeDocker struct {
	mu         sync.Mutex
	info       system.Info
	infoErr    error
	networks   map[string]network.Inspect
	images     map[string]bool
	containers map[string]*fakeContainer
	nextID     int

	failNetCreate, failNetConnect, failNetDisconnect, failNetRemove,
	failCreate, failStart, failStop, failRemove, failList error
	// failCreateAfterCreate creates the container but still returns an error,
	// like a create call cut off after docker acted on it.
	failCreateAfterCreate error

	netCreates     []network.CreateOptions
	netConnects    []netConnect
	netDisconnects []netConnect
	netRemoves     []string
	stops          []string
	removes        []string
	eventFilters   []events.ListOptions
	streams        chan fakeStream // consumed one per Events call
}

type netConnect struct {
	network, container string
	links              []string
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		info: system.Info{
			CgroupDriver: "systemd",
			Runtimes:     map[string]system.RuntimeWithStatus{"runc": {}, sysboxRuntime: {}},
		},
		networks:   map[string]network.Inspect{},
		images:     map[string]bool{"runner:test": true},
		containers: map[string]*fakeContainer{},
		streams:    make(chan fakeStream, 8),
	}
}

func notFound(what string) error { return fmt.Errorf("no such %s: %w", what, cerrdefs.ErrNotFound) }

func (f *fakeDocker) Info(context.Context) (system.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info, f.infoErr
}

func (f *fakeDocker) NetworkInspect(_ context.Context, id string, _ network.InspectOptions) (network.Inspect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.networks[id]
	if !ok {
		return network.Inspect{}, notFound("network " + id)
	}
	return n, nil
}

func (f *fakeDocker) NetworkCreate(_ context.Context, name string, o network.CreateOptions) (network.CreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNetCreate != nil {
		return network.CreateResponse{}, f.failNetCreate
	}
	f.netCreates = append(f.netCreates, o)
	f.networks[name] = network.Inspect{Name: name, Driver: o.Driver, Options: o.Options, Labels: o.Labels, Internal: o.Internal}
	return network.CreateResponse{ID: "net-" + name}, nil
}

func (f *fakeDocker) NetworkConnect(_ context.Context, networkID, containerID string, cfg *network.EndpointSettings) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNetConnect != nil {
		return f.failNetConnect
	}
	if _, ok := f.networks[networkID]; !ok {
		return notFound("network " + networkID)
	}
	var links []string
	if cfg != nil {
		links = cfg.Links
	}
	f.netConnects = append(f.netConnects, netConnect{network: networkID, container: containerID, links: links})
	return nil
}

func (f *fakeDocker) NetworkDisconnect(_ context.Context, networkID, containerID string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNetDisconnect != nil {
		return f.failNetDisconnect
	}
	if _, ok := f.networks[networkID]; !ok {
		return notFound("network " + networkID)
	}
	f.netDisconnects = append(f.netDisconnects, netConnect{network: networkID, container: containerID})
	return nil
}

func (f *fakeDocker) NetworkRemove(_ context.Context, networkID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNetRemove != nil {
		return f.failNetRemove
	}
	if _, ok := f.networks[networkID]; !ok {
		return notFound("network " + networkID)
	}
	delete(f.networks, networkID)
	f.netRemoves = append(f.netRemoves, networkID)
	return nil
}

func (f *fakeDocker) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (image.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.images[ref] {
		return image.InspectResponse{}, notFound("image " + ref)
	}
	return image.InspectResponse{ID: "sha256:" + ref}, nil
}

func (f *fakeDocker) ContainerCreate(_ context.Context, cfg *container.Config, host *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, name string) (container.CreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCreate != nil {
		return container.CreateResponse{}, f.failCreate
	}
	for _, c := range f.containers {
		if c.name == name {
			return container.CreateResponse{}, fmt.Errorf("name in use: %w", cerrdefs.ErrConflict)
		}
	}
	f.nextID++
	id := fmt.Sprintf("%064x", f.nextID)
	f.containers[id] = &fakeContainer{id: id, name: name, cfg: cfg, host: host,
		state: container.State{Status: container.StateCreated}, created: time.Now().Unix()}
	if f.failCreateAfterCreate != nil {
		return container.CreateResponse{}, f.failCreateAfterCreate
	}
	return container.CreateResponse{ID: id}, nil
}

func (f *fakeDocker) lookup(ref string) *fakeContainer {
	if c, ok := f.containers[ref]; ok {
		return c
	}
	for _, c := range f.containers {
		if c.name == ref {
			return c
		}
	}
	return nil
}

func (f *fakeDocker) ContainerStart(_ context.Context, id string, _ container.StartOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStart != nil {
		return f.failStart
	}
	c := f.lookup(id)
	if c == nil {
		return notFound("container " + id)
	}
	c.state = container.State{Status: container.StateRunning, Running: true}
	return nil
}

func (f *fakeDocker) ContainerStop(_ context.Context, id string, _ container.StopOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStop != nil {
		return f.failStop
	}
	c := f.lookup(id)
	if c == nil {
		return notFound("container " + id)
	}
	f.stops = append(f.stops, c.id)
	c.state = container.State{Status: container.StateExited, ExitCode: 143, FinishedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	return nil
}

func (f *fakeDocker) ContainerRemove(_ context.Context, id string, o container.RemoveOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failRemove != nil {
		return f.failRemove
	}
	c := f.lookup(id)
	if c == nil {
		return notFound("container " + id)
	}
	if !o.Force || !o.RemoveVolumes {
		return fmt.Errorf("fake: expected Force and RemoveVolumes")
	}
	f.removes = append(f.removes, c.id)
	delete(f.containers, c.id)
	return nil
}

func (f *fakeDocker) ContainerInspect(_ context.Context, id string) (container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.lookup(id)
	if c == nil {
		return container.InspectResponse{}, notFound("container " + id)
	}
	st := c.state
	return container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: c.id, Name: "/" + c.name, State: &st},
		Config:            c.cfg,
	}, nil
}

func (f *fakeDocker) ContainerList(_ context.Context, o container.ListOptions) ([]container.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failList != nil {
		return nil, f.failList
	}
	var out []container.Summary
	for _, c := range f.containers {
		if !o.All && !c.state.Running {
			continue
		}
		match := true
		for _, l := range o.Filters.Get("label") {
			k, v, _ := strings.Cut(l, "=")
			if c.cfg.Labels[k] != v {
				match = false
			}
		}
		if match {
			out = append(out, container.Summary{ID: c.id, Names: []string{"/" + c.name},
				Labels: c.cfg.Labels, State: c.state.Status, Created: c.created})
		}
	}
	return out, nil
}

func (f *fakeDocker) Events(ctx context.Context, o events.ListOptions) (<-chan events.Message, <-chan error) {
	f.mu.Lock()
	f.eventFilters = append(f.eventFilters, o)
	f.mu.Unlock()
	select {
	case s := <-f.streams:
		return s.msgs, s.errs
	default:
		// No scripted stream: behave like an idle connection.
		errs := make(chan error, 1)
		go func() { <-ctx.Done(); errs <- ctx.Err() }()
		return nil, errs
	}
}

// exit marks a container dead as the kernel would and returns the event.
func (f *fakeDocker) exit(id string, code int, oom bool) events.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.lookup(id)
	c.state = container.State{Status: container.StateExited, ExitCode: code, OOMKilled: oom,
		FinishedAt: time.Unix(1_700_000_000, 0).UTC().Format(time.RFC3339Nano)}
	attrs := map[string]string{"exitCode": fmt.Sprint(code), "name": c.name}
	for k, v := range c.cfg.Labels {
		attrs[k] = v
	}
	return events.Message{Type: events.ContainerEventType, Action: events.ActionDie, Actor: events.Actor{ID: c.id, Attributes: attrs}}
}

func (f *fakeDocker) container(name string) *fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookup(name)
}

func (f *fakeDocker) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.containers)
}

// fakeClock is a manually advanced clock. After channels fire on Advance.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []clockWaiter
}

type clockWaiter struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.waiters = append(c.waiters, clockWaiter{at: c.now.Add(d), ch: ch})
	return ch
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.at.After(c.now) {
			w.ch <- c.now
		} else {
			kept = append(kept, w)
		}
	}
	c.waiters = kept
}

func (c *fakeClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

// fakeQuota records calls; supported toggles whether the executor uses it.
type fakeQuota struct {
	mu        sync.Mutex
	supported bool
	setErr    error
	limits    map[string]int64
	cleared   []string
}

func newFakeQuota() *fakeQuota { return &fakeQuota{supported: true, limits: map[string]int64{}} }

func (q *fakeQuota) Supported() bool { return q.supported }

func (q *fakeQuota) Set(path string, bytes int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.setErr != nil {
		return q.setErr
	}
	q.limits[path] = bytes
	return nil
}

func (q *fakeQuota) Clear(path string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.limits, path)
	q.cleared = append(q.cleared, path)
	return nil
}

func (q *fakeQuota) Usage(string) (int64, error) { return 0, nil }

func (q *fakeQuota) snapshot() (map[string]int64, []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	m := map[string]int64{}
	for k, v := range q.limits {
		m[k] = v
	}
	return m, append([]string(nil), q.cleared...)
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// waitFor polls cond; the executor's goroutines have no other sync points
// visible to tests.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 5*time.Second, time.Millisecond, what)
}
