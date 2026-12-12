package bridge

import (
	"slices"
	"strings"
)

// NetworkFilter limits access to bridged rooms. A nil filter allows all
// classified networks. An empty, non-nil filter allows none.
type NetworkFilter []string

func (f NetworkFilter) Allows(network string) bool {
	return network != "" && (f == nil || slices.Contains(f, network))
}

func (f NetworkFilter) where() (string, []any) {
	if f == nil {
		return "network <> ''", nil
	}
	if len(f) == 0 {
		return "0", nil
	}
	args := make([]any, len(f))
	for i, network := range f {
		args[i] = network
	}
	return "network <> '' AND network IN (" + strings.Repeat("?,", len(f)-1) + "?)", args
}
