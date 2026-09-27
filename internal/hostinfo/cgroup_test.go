package hostinfo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeCgroupFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, "sys/fs/cgroup", rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestSlicePath(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"lantern.slice", "lantern.slice"},
		{"lantern-ci.slice", "lantern.slice/lantern-ci.slice"},
		{"a-b-c.slice", "a.slice/a-b.slice/a-b-c.slice"},
		{"-.slice", "-.slice"},
	} {
		require.Equal(t, tc.want, SlicePath(tc.in), tc.in)
	}
}

func TestSliceMemoryUsage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   map[string]string
		slice   string
		want    int64
		wantErr bool
	}{
		{
			name:  "working set excludes inactive page cache",
			slice: "lantern.slice",
			files: map[string]string{
				"lantern.slice/memory.current": "5368709120\n",
				"lantern.slice/memory.stat":    "anon 3221225472\nfile 2147483648\ninactive_file 1073741824\nactive_file 1073741824\n",
			},
			want: 4 << 30,
		},
		{
			name:  "no memory.stat: memory.current as is",
			slice: "lantern.slice",
			files: map[string]string{"lantern.slice/memory.current": "1048576"},
			want:  1 << 20,
		},
		{
			name:  "nested slice",
			slice: "lantern-ci.slice",
			files: map[string]string{"lantern.slice/lantern-ci.slice/memory.current": "4096"},
			want:  4096,
		},
		{name: "slice not created yet", slice: "lantern.slice", wantErr: true},
		{name: "no slice configured", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tc.files {
				writeCgroupFile(t, root, rel, content)
			}
			got, err := newProbe(Options{Root: root, Slice: tc.slice}).SliceMemoryUsage()
			if tc.wantErr {
				require.ErrorIs(t, err, ErrNoCgroup)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestContainerMemoryPeak(t *testing.T) {
	const id = "0123456789abcdef"
	for _, tc := range []struct {
		name    string
		slice   string
		file    string
		content string
		want    int64
		wantErr error
	}{
		{name: "systemd driver under the slice", slice: "lantern.slice", file: "lantern.slice/docker-" + id + ".scope/memory.peak", content: "4080218931\n", want: 4080218931},
		{name: "cgroupfs driver", slice: "lantern.slice", file: "docker/" + id + "/memory.peak", content: "123", want: 123},
		{name: "container gone or kernel < 5.19", slice: "lantern.slice", wantErr: ErrNoCgroup},
		{name: "garbage", slice: "lantern.slice", file: "lantern.slice/docker-" + id + ".scope/memory.peak", content: "max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.file != "" {
				writeCgroupFile(t, root, tc.file, tc.content)
			}
			got, err := newProbe(Options{Root: root, Slice: tc.slice}).ContainerMemoryPeak(id)
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			case tc.want == 0:
				require.Error(t, err)
			default:
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}

	_, err := newProbe(Options{Root: t.TempDir()}).ContainerMemoryPeak("../../etc")
	require.Error(t, err, "ids that could escape the cgroup tree are refused")
}
