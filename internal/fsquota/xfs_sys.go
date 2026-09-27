package fsquota

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// golang.org/x/sys/unix has no wrappers for the fsxattr ioctls or the XFS
// quotactl commands, so the structures and request numbers from
// <linux/fs.h> and <linux/dqblk_xfs.h> are reproduced here.

const (
	fsIocFsGetXattr    = 0x801c581f // _IOR('X', 31, struct fsxattr)
	fsIocFsSetXattr    = 0x401c5820 // _IOW('X', 32, struct fsxattr)
	fsXflagProjInherit = 0x00000200

	qXGetQuota = 0x5803 // XQM_CMD(3)
	qXSetQLim  = 0x5804 // XQM_CMD(4)
	prjQuota   = 2      // PRJQUOTA

	fsDquotVersion = 1
	fsProjQuota    = 2 // FS_PROJ_QUOTA
	fsDqBSoft      = 1 << 2
	fsDqBHard      = 1 << 3

	basicBlock = 512 // XFS quota block counts are in 512-byte units
)

// fsxattr mirrors struct fsxattr (28 bytes).
type fsxattr struct {
	Xflags     uint32
	Extsize    uint32
	Nextents   uint32
	Projid     uint32
	Cowextsize uint32
	Pad        [8]byte
}

// fsDiskQuota mirrors struct fs_disk_quota (112 bytes); Go's natural
// alignment matches the C layout field for field.
type fsDiskQuota struct {
	Version      int8
	Flags        int8
	Fieldmask    uint16
	ID           uint32
	BlkHardlimit uint64
	BlkSoftlimit uint64
	InoHardlimit uint64
	InoSoftlimit uint64
	Bcount       uint64
	Icount       uint64
	Itimer       int32
	Btimer       int32
	Iwarns       uint16
	Bwarns       uint16
	ItimerHi     int8
	BtimerHi     int8
	RtbtimerHi   int8
	Padding2     int8
	RtbHardlimit uint64
	RtbSoftlimit uint64
	Rtbcount     uint64
	Rtbtimer     int32
	Rtbwarns     uint16
	Padding3     int16
	Padding4     [8]byte
}

// projectOps is the kernel surface XFS needs; tests substitute a fake.
type projectOps interface {
	// SetProjectTree stamps id on dir and everything beneath it on the same
	// filesystem. inherit sets PROJINHERIT on directories so new files join
	// the project; id 0 with inherit=false detaches the tree.
	SetProjectTree(dir string, id uint32, inherit bool) error
	// SetLimit sets the hard block limit for id; 0 removes the limit.
	SetLimit(id uint32, bytes int64) error
	// Usage returns bytes and inodes charged to id.
	Usage(id uint32) (bytes, inodes int64, err error)
}

type sysOps struct {
	device string // block device backing the filesystem, for quotactl(2)
}

func (o sysOps) SetProjectTree(dir string, id uint32, inherit bool) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		// Only directories and regular files carry the attribute we need;
		// opening anything else (fifos, devices, symlinks) is unsafe or
		// impossible without following it.
		if !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}
		return setProjectID(path, id, inherit && d.IsDir())
	})
}

func setProjectID(path string, id uint32, inherit bool) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer unix.Close(fd)

	var attr fsxattr
	if err := ioctlFsxattr(fd, fsIocFsGetXattr, &attr); err != nil {
		return fmt.Errorf("FS_IOC_FSGETXATTR %s: %w", path, err)
	}
	attr.Projid = id
	if inherit {
		attr.Xflags |= fsXflagProjInherit
	} else {
		attr.Xflags &^= fsXflagProjInherit
	}
	if err := ioctlFsxattr(fd, fsIocFsSetXattr, &attr); err != nil {
		return fmt.Errorf("FS_IOC_FSSETXATTR %s: %w", path, err)
	}
	return nil
}

func ioctlFsxattr(fd int, req uintptr, attr *fsxattr) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(attr)))
	if errno != 0 {
		return errno
	}
	return nil
}

func (o sysOps) SetLimit(id uint32, bytes int64) error {
	blocks := uint64((bytes + basicBlock - 1) / basicBlock)
	dq := fsDiskQuota{
		Version:      fsDquotVersion,
		Flags:        fsProjQuota,
		Fieldmask:    fsDqBSoft | fsDqBHard,
		ID:           id,
		BlkHardlimit: blocks,
		BlkSoftlimit: 0, // hard limit only: no grace period semantics
	}
	if err := o.quotactl(qXSetQLim, id, &dq); err != nil {
		return fmt.Errorf("quotactl Q_XSETQLIM project %d on %s: %w", id, o.device, err)
	}
	return nil
}

func (o sysOps) Usage(id uint32) (int64, int64, error) {
	var dq fsDiskQuota
	if err := o.quotactl(qXGetQuota, id, &dq); err != nil {
		// No dquot has been allocated for an ID that never owned anything.
		if errors.Is(err, unix.ENOENT) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("quotactl Q_XGETQUOTA project %d on %s: %w", id, o.device, err)
	}
	return int64(dq.Bcount) * basicBlock, int64(dq.Icount), nil
}

func (o sysOps) quotactl(cmd int, id uint32, dq *fsDiskQuota) error {
	dev, err := unix.BytePtrFromString(o.device)
	if err != nil {
		return err
	}
	qcmd := cmd<<8 | prjQuota // QCMD(cmd, PRJQUOTA)
	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL, uintptr(qcmd), uintptr(unsafe.Pointer(dev)),
		uintptr(id), uintptr(unsafe.Pointer(dq)), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
