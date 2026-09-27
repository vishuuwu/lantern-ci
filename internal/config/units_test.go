package config

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseBytes(t *testing.T) {
	tests := []struct {
		in      string
		want    int64
		wantErr string
	}{
		{in: "1024", want: 1024},
		{in: "0", want: 0},
		{in: "512Mi", want: 512 << 20},
		{in: "10Gi", want: 10 << 30},
		{in: "1.5Gi", want: 3 << 29},
		{in: "2Ti", want: 2 << 40},
		{in: "4Ki", want: 4096},
		{in: "20G", want: 20e9},
		{in: "3M", want: 3e6},
		{in: "7k", want: 7000},
		{in: " 1Gi ", want: 1 << 30},
		{in: "", wantErr: "empty size"},
		{in: "10GB", wantErr: "invalid size"},
		{in: "Gi", wantErr: "invalid size"},
		{in: "-1Gi", wantErr: "negative"},
		{in: "-5", wantErr: "negative"},
		{in: "abc", wantErr: "invalid size"},
		{in: "99999999Pi", wantErr: "too large"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseBytes(tt.in)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{1000, "1000"},
		{1024, "1Ki"},
		{512 << 20, "512Mi"},
		{10 << 30, "10Gi"},
		{3 << 29, "1.5Gi"},
		{1<<30 + 1, "1Gi"}, // rounds to two decimals
		{2 << 40, "2Ti"},
		{-(2 << 30), "-2Gi"},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, FormatBytes(tt.in), "FormatBytes(%d)", tt.in)
	}
	for _, n := range []int64{1 << 10, 5 << 20, 3 << 29, 7 << 40} {
		back, err := ParseBytes(FormatBytes(n))
		require.NoError(t, err)
		require.Equal(t, n, back)
	}
}

func TestDurationJSON(t *testing.T) {
	for _, tt := range []struct {
		d    time.Duration
		want string
	}{
		{15 * time.Minute, `"15m"`},
		{time.Hour, `"1h"`},
		{90 * time.Minute, `"1h30m"`},
		{30 * time.Second, `"30s"`},
		{0, `"0s"`},
		{1500 * time.Millisecond, `"1.5s"`},
	} {
		b, err := json.Marshal(Duration{tt.d})
		require.NoError(t, err)
		require.Equal(t, tt.want, string(b))

		var back Duration
		require.NoError(t, json.Unmarshal(b, &back))
		require.Equal(t, tt.d, back.Duration)
	}

	var d Duration
	require.NoError(t, json.Unmarshal([]byte("null"), &d))
	require.Zero(t, d.Duration)
	require.ErrorContains(t, json.Unmarshal([]byte(`15`), &d), "must be a string")
	require.ErrorContains(t, json.Unmarshal([]byte(`"15 minutes"`), &d), "invalid duration")
}

func TestCPUSet(t *testing.T) {
	tests := []struct {
		in      string
		want    []int
		canon   string
		wantErr string
	}{
		{in: "4-15", want: []int{4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, canon: "4-15"},
		{in: "0,2,4-6", want: []int{0, 2, 4, 5, 6}, canon: "0,2,4-6"},
		{in: "3,1-2,2", want: []int{1, 2, 3}, canon: "1-3"},
		{in: "7", want: []int{7}, canon: "7"},
		{in: "", wantErr: "empty"},
		{in: "5-3", wantErr: "bad range"},
		{in: "a-b", wantErr: "bad cpu"},
		{in: "1,,2", wantErr: "bad cpu"},
		{in: "-1", wantErr: "bad cpu"},
		{in: "0-4000000000", wantErr: "out of range"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseCPUSet(tt.in)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.canon, FormatCPUSet(got))
		})
	}
}
