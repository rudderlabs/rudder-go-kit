package netutil

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewCidrRanges(t *testing.T) {
	tests := []struct {
		name      string
		cidrs     []string
		wantErr   bool
		wantCount int
	}{
		{
			name:      "valid IPv4 and IPv6 CIDRs",
			cidrs:     []string{"10.0.0.0/8", "fc00::/7"},
			wantErr:   false,
			wantCount: 2,
		},
		{
			name:      "invalid CIDR",
			cidrs:     []string{"10.0.0.0/8", "invalid"},
			wantErr:   true,
			wantCount: 0,
		},
		{
			name:      "empty CIDR list",
			cidrs:     []string{},
			wantErr:   false,
			wantCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ranges, err := NewCidrRanges(tt.cidrs)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Len(t, ranges, tt.wantCount)
			}
		})
	}
}

func TestCidrRanges_Contains(t *testing.T) {
	cidrs := []string{"10.0.0.0/8", "192.168.0.0/16", "fc00::/7"}
	ranges, err := NewCidrRanges(cidrs)
	require.NoError(t, err)

	tests := []struct {
		ip      string
		want    bool
		comment string
	}{
		{"10.1.2.3", true, "in 10.0.0.0/8"},
		{"192.168.1.1", true, "in 192.168.0.0/16"},
		{"8.8.8.8", false, "not in any range"},
		{"fc00::1", true, "in fc00::/7"},
		{"fe80::1", false, "not in any range"},
	}

	for _, tt := range tests {
		t.Run(tt.ip, func(t *testing.T) {
			ip := net.ParseIP(tt.ip)
			require.Equal(t, tt.want, ranges.Contains(ip), tt.comment)
		})
	}
}

func TestPrivateCidrRanges_Defaults(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{"10.0.0.1", true},
		{"172.16.0.1", true},
		{"192.168.1.1", true},
		{"127.0.0.1", true},
		{"169.254.169.254", true},
		{"0.0.0.0", true},
		{"0.1.2.3", true},
		{"fc00::1", true},
		{"fe80::1", true},
		{"::1", true},
		{"::", true},
		{"::ffff:127.0.0.1", true},
		{"100.64.0.1", true},
		{"100.127.255.254", true},
		{"100.128.0.1", false},
		{"8.8.8.8", false},
		{"1.0.0.1", false},
		{"2001:4860:4860::8888", false},
		{"::2", false},
	}
	for _, tt := range tests {
		t.Run(tt.ip, func(t *testing.T) {
			ip := net.ParseIP(tt.ip)
			require.NotNil(t, ip)
			require.Equal(t, tt.want, DefaultPrivateCidrRanges.Contains(ip))
		})
	}
}

func TestCidrRanges_String(t *testing.T) {
	cidrs := []string{"10.0.0.0/8", "192.168.0.0/16", "fc00::/7"}
	ranges, err := NewCidrRanges(cidrs)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.0/8,192.168.0.0/16,fc00::/7", ranges.String())
}
