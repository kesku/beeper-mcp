package config

import (
	"reflect"
	"testing"
)

func TestNetworkConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  []string
	}{
		{name: "legacy default", want: []string{"whatsapp", "linkedin"}},
		{name: "all bridges", value: "*", want: nil},
		{name: "explicit allowlist", value: " telegram, Signal ", want: []string{"telegram", "signal"}},
		{name: "empty allowlist", value: " , ", want: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NETWORKS", tc.value)
			if got := LoadRuntime().Networks; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("networks = %#v, want %#v", got, tc.want)
			}
		})
	}
}
