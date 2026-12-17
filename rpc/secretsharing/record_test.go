package secretsharing

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nspcc-dev/neo-go/pkg/rpcclient/unwrap"
	"github.com/stretchr/testify/require"
)

func TestIsAccessDenied(t *testing.T) {
	for _, msg := range []string{
		"recipient is not a member", "recipient key mismatch", "record not found", "record expired", "request not found",
		"unexpected domain owner", "domain has a delegated admin", "token not found", "name has expired", "parent domain has expired",
	} {
		t.Run(msg, func(t *testing.T) {
			require.True(t, IsAccessDenied(unwrap.Exception(msg)))
			fault := unwrap.Exception(fmt.Sprintf("at instruction 42 (THROW): unhandled exception: %q", msg))
			require.True(t, IsAccessDenied(fmt.Errorf("read record: %w", fault)))
			require.False(t, IsAccessDenied(errors.New(msg)))
		})
	}
	require.False(t, IsAccessDenied(nil))
	require.False(t, IsAccessDenied(unwrap.Exception("contract not found")))
	require.False(t, IsAccessDenied(unwrap.Exception("unhandled exception: record not found in cache")))
}
