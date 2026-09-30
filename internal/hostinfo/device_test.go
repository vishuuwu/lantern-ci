package hostinfo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const deviceRoot = "testdata/device"

func deviceProbe() *Probe {
	return New(Options{Root: deviceRoot}, discard())
}

func TestResolveDataDevice(t *testing.T) {
	p := deviceProbe()
	tests := []struct {
		name    string
		dataDir string
		want    string
	}{
		{"loop device backing a file on its own partition", "/var/lib/lantern", "nvme0n1"},
		{"direct partition, no loop", "/var/lib/direct", "sdb"},
		{"direct whole device", "/var/lib/directwhole", "xvdz"},
		{"bind mount of the same loop-backed volume", "/mnt/ci-bind", "nvme0n1"},
		{"device-mapper with exactly one slave", "/var/lib/lvm", "nvme0n1"},
		{"device-mapper with multiple slaves: best-effort falls back to the dm device itself", "/var/lib/raid", "dm-1"},
		{"loop device whose whole device has no partition", "/var/lib/looped", "loop5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := p.ResolveDataDevice(tt.dataDir)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestResolveDataDeviceUnresolvable(t *testing.T) {
	p := deviceProbe()
	_, err := p.ResolveDataDevice("/var/lib/nfsdata")
	require.ErrorIs(t, err, ErrDeviceUnresolvable)
	require.ErrorContains(t, err, "not a device")
}

// TestResolveDataDeviceGracefulFallback exercises the pattern admission
// uses: resolution failing is a plain error the caller logs once and falls
// back from, never a crash.
func TestResolveDataDeviceGracefulFallback(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "proc/self"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "proc/self/mountinfo"),
		[]byte("22 1 0:1 / / rw - tmpfs tmpfs rw\n"), 0o644))
	p := New(Options{Root: root}, discard())
	_, err := p.ResolveDataDevice("/data")
	require.Error(t, err, "no mount contains /data; falls back rather than crashing")
	_, err = p.ResolveDataDevice("/")
	require.ErrorIs(t, err, ErrDeviceUnresolvable, "tmpfs has no backing device")
}

// fakeMonoClock is a minimal fake clock local to this test file (the
// admission package has its own, unexported, equivalent).
type fakeMonoClock struct{ t time.Time }

func (c *fakeMonoClock) Now() time.Time          { return c.t }
func (c *fakeMonoClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

func TestDeviceIOBusyPercent(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "proc"), 0o755))
	clk := &fakeMonoClock{t: time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)}
	p := New(Options{Root: root, Now: clk.Now}, discard())

	// A real diskstats line has 3 identifying columns then 11+ numeric
	// stat fields; field 13 overall (index 9 of the numeric fields) is
	// "milliseconds spent doing I/Os", the busy-time counter.
	write := func(ioMs int64) {
		line := fmt.Sprintf("259    2 nvme0n1 1000 5 68359 300 4000 6 68359 %d %d %d 0\n", ioMs, ioMs, ioMs)
		require.NoError(t, os.WriteFile(filepath.Join(root, "proc/diskstats"), []byte(line), 0o644))
	}

	// First sample: nothing to diff against yet.
	write(1000)
	pct, err := p.DeviceIOBusyPercent(context.Background(), "nvme0n1")
	require.NoError(t, err)
	require.Zero(t, pct)

	// Second sample, 1000ms later, ms-doing-io advanced by 420ms: matches
	// the production incident's "42% busy at 35MB/s" figure exactly (420ms
	// of I/O time out of 1000ms of wall time = 42%).
	clk.Advance(time.Second)
	write(1420)
	pct, err = p.DeviceIOBusyPercent(context.Background(), "nvme0n1")
	require.NoError(t, err)
	require.InDelta(t, 42.0, pct, 0.001)

	// A third sample 500ms later, +100ms of I/O time: 100/500*100 = 20%.
	clk.Advance(500 * time.Millisecond)
	write(1520)
	pct, err = p.DeviceIOBusyPercent(context.Background(), "nvme0n1")
	require.NoError(t, err)
	require.InDelta(t, 20.0, pct, 0.001)

	// Never above 100%, even if the counter jumps implausibly far.
	clk.Advance(100 * time.Millisecond)
	write(999999)
	pct, err = p.DeviceIOBusyPercent(context.Background(), "nvme0n1")
	require.NoError(t, err)
	require.Equal(t, 100.0, pct)

	// A counter that goes backwards (device replaced) never reports
	// negative busy time.
	clk.Advance(100 * time.Millisecond)
	write(0)
	pct, err = p.DeviceIOBusyPercent(context.Background(), "nvme0n1")
	require.NoError(t, err)
	require.Zero(t, pct)

	// Unknown device.
	_, err = p.DeviceIOBusyPercent(context.Background(), "nope")
	require.ErrorContains(t, err, "not found")

	// Cancelled context is respected before any I/O.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = p.DeviceIOBusyPercent(ctx, "nvme0n1")
	require.ErrorIs(t, err, context.Canceled)
}

func TestReadDiskstatsIOMsOldKernelFormat(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "proc"), 0o755))
	// Pre-2.6.25 partition-only format: 7 columns total, no I/O-time field.
	require.NoError(t, os.WriteFile(filepath.Join(root, "proc/diskstats"),
		[]byte("   8    1 sda1 100 200 300 400\n"), 0o644))
	p := New(Options{Root: root}, discard())
	_, err := p.readDiskstatsIOMs("sda1")
	require.ErrorContains(t, err, "predates I/O-time accounting")
}
