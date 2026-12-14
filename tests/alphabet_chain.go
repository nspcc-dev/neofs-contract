package tests

import (
	"testing"

	"github.com/nspcc-dev/neo-go/pkg/config"
	"github.com/nspcc-dev/neo-go/pkg/core/native/nativenames"
	"github.com/nspcc-dev/neo-go/pkg/crypto/keys"
	"github.com/nspcc-dev/neo-go/pkg/neotest"
	"github.com/nspcc-dev/neo-go/pkg/neotest/chain"
	"github.com/nspcc-dev/neo-go/pkg/smartcontract"
	"github.com/nspcc-dev/neo-go/pkg/wallet"
	"github.com/stretchr/testify/require"
)

// NewExecutorWithAlphabet creates a single-validator chain with a funded
// committee and its single-signature accounts in Neo's getCommittee order.
func NewExecutorWithAlphabet(t testing.TB, size int) (*neotest.Executor, []neotest.SingleSigner) {
	t.Helper()
	require.Positive(t, size)
	accounts := make([]*wallet.Account, size)
	bc, validator := chain.NewSingleWithCustomConfig(t, func(cfg *config.Blockchain) {
		cfg.KeepOnlyLatestState = true
		for i := 1; i < size; i++ {
			acc, err := wallet.NewAccount()
			require.NoError(t, err)
			accounts[i] = acc
			cfg.StandbyCommittee = append(cfg.StandbyCommittee, acc.PublicKey().StringCompressed())
		}
	})
	accounts[0] = validator.(neotest.MultiSigner).Single(0).Account()
	pubs := make(keys.PublicKeys, size)
	for i, acc := range accounts {
		pubs[i] = acc.PublicKey()
	}
	for _, acc := range accounts {
		require.NoError(t, acc.ConvertMultisig(smartcontract.GetMajorityHonestNodeCount(size), pubs))
	}
	committee := neotest.NewMultiSigner(accounts...)
	e := neotest.NewExecutor(t, bc, validator, committee)
	gas := e.ValidatorInvoker(e.NativeHash(t, nativenames.Gas))
	fund := func(s neotest.Signer) {
		gas.Invoke(t, true, "transfer", validator.ScriptHash(), s.ScriptHash(), int64(1000_0000_0000), nil)
	}
	if committee.ScriptHash() != validator.ScriptHash() {
		fund(committee)
	}
	members := make([]neotest.SingleSigner, size)
	for i := range members {
		members[i] = committee.Single(i)
		fund(members[i])
	}
	return e, members
}
