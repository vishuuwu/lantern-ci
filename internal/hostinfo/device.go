package hostinfo

// device.go resolves the physical whole block device backing DataDir and
// reports its live I/O busy percentage from /proc/diskstats, so admission
// can gate on real local disk contention (ADR-015) instead of host-wide
// /proc/pressure/io, which also counts processes blocked on unrelated
// network-mount I/O and can false-trigger from a noisy neighbor.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrDeviceUnresolvable means the data dir's backing whole block device
// could not be determined: a network filesystem root, an overlay with no
// single device, an unsupported device-mapper topology (see
// ResolveDataDevice), or any other exotic setup. Callers fall back to
// host-wide IO PSI; this is never a fatal error.
var ErrDeviceUnresolvable = errors.New("hostinfo: data dir device unresolvable")

// maxResolveDepth bounds the loop/device-mapper chase so a pathological or
// cyclic sysfs layout can never hang resolution.
const maxResolveDepth = 8

// ResolveDataDevice walks from dataDir's mountpoint down to the whole block
// device backing it:
//
//  1. The mount's source device (e.g. "/dev/loop27"), from mountinfo.
//  2. Through a loop device if present: /sys/block/loopN/loop/backing_file
//     names the file the loop device serves, which is then re-resolved
//     through its own mount (e.g. loop27 -> lantern-data.img on / -> the
//     partition backing /).
//  3. Through device-mapper, best effort: only when the immediate device
//     node is a literal "/dev/dm-N" (not a "/dev/mapper/<name>" symlink,
//     which needs a real stat() on a device special file that a fixture
//     tree cannot stand in for) and it has exactly one slave device (a
//     striped or mirrored volume spanning several physical disks has no
//     single device to attribute I/O to, so it is left unresolved).
//  4. Stripping any partition suffix by finding the whole device under
//     /sys/block (a partition appears as a subdirectory of its whole
//     device's own directory there, e.g. /sys/block/nvme0n1/nvme0n1p2).
//
// It returns ErrDeviceUnresolvable, wrapping the reason, when the chain
// cannot be completed.
func (p *Probe) ResolveDataDevice(dataDir string) (string, error) {
	mnt, err := p.MountFor(dataDir)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDeviceUnresolvable, err)
	}
	name, ok := strings.CutPrefix(mnt.Source, "/dev/")
	if !ok || name == "" {
		return "", fmt.Errorf("%w: mount source %q is not a device (network filesystem or bind mount)", ErrDeviceUnresolvable, mnt.Source)
	}

	for range maxResolveDepth {
		if backing, ok := p.loopBackingFile(name); ok {
			next, err := p.deviceFor(backing)
			if err != nil {
				return "", fmt.Errorf("%w: loop device %s backs %s: %v", ErrDeviceUnresolvable, name, backing, err)
			}
			name = next
			continue
		}
		if slave, ok := p.singleDMSlave(name); ok {
			name = slave
			continue
		}
		break
	}

	whole, err := p.wholeDevice(name)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDeviceUnresolvable, err)
	}
	return whole, nil
}

// deviceFor resolves the mount holding hostPath to its own "/dev/..." source
// device name (without the "/dev/" prefix).
func (p *Probe) deviceFor(hostPath string) (string, error) {
	mnt, err := p.MountFor(hostPath)
	if err != nil {
		return "", err
	}
	name, ok := strings.CutPrefix(mnt.Source, "/dev/")
	if !ok || name == "" {
		return "", fmt.Errorf("mounted on %q, not a device", mnt.Source)
	}
	return name, nil
}

// loopBackingFile reads /sys/block/<name>/loop/backing_file, the file a loop
// device serves. Ok is false when name is not a loop device.
func (p *Probe) loopBackingFile(name string) (backing string, ok bool) {
	b, err := os.ReadFile(p.path(filepath.Join("/sys/block", name, "loop/backing_file")))
	if err != nil {
		return "", false
	}
	s := strings.TrimSpace(string(b))
	// The kernel appends " (deleted)" when the backing file was unlinked
	// while still open; the path itself is still meaningful to resolve.
	s = strings.TrimSuffix(s, " (deleted)")
	if s == "" {
		return "", false
	}
	return s, true
}

// singleDMSlave returns the sole underlying device of a device-mapper
// device (best effort: see ResolveDataDevice). Ok is false when name is not
// a "dm-N" device, or has zero or more than one slave.
func (p *Probe) singleDMSlave(name string) (string, bool) {
	if !strings.HasPrefix(name, "dm-") {
		return "", false
	}
	entries, err := os.ReadDir(p.path(filepath.Join("/sys/block", name, "slaves")))
	if err != nil || len(entries) != 1 {
		return "", false
	}
	return entries[0].Name(), true
}

// wholeDevice resolves name to its whole block device: itself if it is
// already one (has its own /sys/block entry), or the parent directory under
// /sys/block that contains it as a partition subdirectory.
func (p *Probe) wholeDevice(name string) (string, error) {
	root := p.path("/sys/block")
	if fi, err := os.Stat(filepath.Join(root, name)); err == nil && fi.IsDir() {
		return name, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("list /sys/block: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if fi, err := os.Stat(filepath.Join(root, e.Name(), name)); err == nil && fi.IsDir() {
			return e.Name(), nil
		}
	}
	return "", fmt.Errorf("no whole block device found for %q under /sys/block", name)
}

// diskstatsSample is one /proc/diskstats reading for a device, kept so
// DeviceIOBusyPercent computes a delta against the previous call instead of
// blocking on two spaced-out reads inside a hot admission path — the same
// carry-state-across-ticks pattern the elastic memory ceiling uses (see
// internal/admission/elastic.go).
type diskstatsSample struct {
	at   time.Time
	ioMs int64
}

// DeviceIOBusyPercent returns the percentage of wall-clock time the named
// whole block device spent doing I/O since the last call for that device,
// computed the way `iostat`'s %util does: the delta of /proc/diskstats
// field 13 ("milliseconds spent doing I/Os") divided by the elapsed
// wall-clock time. The first call for a device has no previous sample to
// diff against and returns 0 with no error; callers on a ticking cadence
// (admission's probe cache, refreshed every ProbeTTL) get a real value from
// the second call onward.
func (p *Probe) DeviceIOBusyPercent(ctx context.Context, device string) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ioMs, err := p.readDiskstatsIOMs(device)
	if err != nil {
		return 0, err
	}
	cur := diskstatsSample{at: p.now(), ioMs: ioMs}

	p.devMu.Lock()
	defer p.devMu.Unlock()
	if p.devSamples == nil {
		p.devSamples = make(map[string]diskstatsSample)
	}
	prev, ok := p.devSamples[device]
	p.devSamples[device] = cur
	if !ok {
		return 0, nil
	}

	wallMs := cur.at.Sub(prev.at).Milliseconds()
	if wallMs <= 0 {
		return 0, fmt.Errorf("device %s: clock did not advance since the last sample", device)
	}
	delta := cur.ioMs - prev.ioMs
	if delta < 0 {
		delta = 0 // counters reset: device replaced, or wrapped
	}
	pct := float64(delta) / float64(wallMs) * 100
	return min(pct, 100), nil
}

// readDiskstatsIOMs returns field 13 (1-indexed: major, minor, name, then
// the numeric stat fields) of device's /proc/diskstats line: milliseconds
// spent doing I/Os. That field has existed since it was added in Linux
// 2.6.25 (2008) for every device that reports the full 11-field stat set (14
// columns total, or more once discard/flush stats were added later).
// Kernels before that reported only 4 stat fields for partitions (reads,
// read-sectors, writes, write-sectors; 7 columns total) with no I/O-time
// accounting at all, so busy% cannot be computed from them; that ancient
// shape is detected by field count and rejected rather than misread.
func (p *Probe) readDiskstatsIOMs(device string) (int64, error) {
	b, err := os.ReadFile(p.path("/proc/diskstats"))
	if err != nil {
		return 0, fmt.Errorf("read diskstats: %w", err)
	}
	for line := range strings.Lines(string(b)) {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[2] != device {
			continue
		}
		stats := fields[3:]
		if len(stats) < 11 {
			return 0, fmt.Errorf("diskstats: device %s reports only %d stat fields (kernel predates I/O-time accounting)", device, len(stats))
		}
		v, err := strconv.ParseInt(stats[9], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("diskstats: parse %s field 13 %q: %w", device, stats[9], err)
		}
		return v, nil
	}
	return 0, fmt.Errorf("diskstats: device %s not found", device)
}
