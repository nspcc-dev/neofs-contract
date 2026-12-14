package tests

import (
	"bytes"
	"crypto/sha256"
	"math/big"
	"strconv"
	"testing"

	"github.com/nspcc-dev/neo-go/pkg/neotest"
	"github.com/nspcc-dev/neo-go/pkg/util"
	"github.com/nspcc-dev/neofs-contract/rpc/secretsharing"
	"github.com/stretchr/testify/require"
)

// The contract transports opaque packets; participants verify the cryptography.
var (
	secretDescriptor = bytes.Repeat([]byte{0xab}, 32<<10)
	secretCommittee  = sha256.Sum256(secretDescriptor)
	dkgPhases        = []struct {
		id      int
		method  string
		payload []byte
	}{
		{secretsharing.DKGPhaseKeys, "submitDKGKey", append([]byte{4}, make([]byte, 64)...)},
		{secretsharing.DKGPhaseDeals, "submitDKGDeals", make([]byte, 1100)},
		{secretsharing.DKGPhaseResponses, "submitDKGResponse", make([]byte, 97)},
		{secretsharing.DKGPhaseConfirmations, "confirmDKG", secretDescriptor},
	}
)

func startDKG(t *testing.T, svc *neotest.ContractInvoker, deadline int64) util.Uint256 {
	t.Helper()
	inv := svc.CommitteeInvoker(svc.Hash)
	tx := inv.PrepareInvoke(t, "startDKG", deadline)
	inv.AddBlockCheckHalt(t, tx)
	result := inv.CheckHalt(t, tx.Hash())
	require.Equal(t, tx.Hash().BytesBE(), itemBytes(t, result.Stack[0]))
	require.Len(t, result.Events, 1)
	assertNotificationEvent(t, result.Events[0], "DKGPhaseChanged", tx.Hash().BytesBE(), big.NewInt(secretsharing.DKGPhaseKeys))
	return tx.Hash()
}

func TestSecretSharingDKG(t *testing.T) {
	for _, tc := range []struct{ size, threshold int }{{1, 1}, {2, 2}, {3, 3}, {5, 4}, {7, 5}, {29, 20}} {
		t.Run(strconv.Itoa(tc.size), func(t *testing.T) {
			testSecretSharingDKG(t, tc.size, tc.threshold)
		})
	}
}

func testSecretSharingDKG(t *testing.T, size, threshold int) {
	_, svc, members, deadline := deploySecretSharing(t, size)
	committee := svc.CommitteeInvoker(svc.Hash)
	last := size - 1
	first := svc.WithSigners(members[0])
	state := func() secretsharing.SecretsharingDKGState {
		t.Helper()
		res, err := svc.TestInvoke(t, "getDKG")
		require.NoError(t, err)
		var s secretsharing.SecretsharingDKGState
		require.NoError(t, s.FromStackItem(res.Pop().Item()))
		return s
	}
	require.Equal(t, int64(secretsharing.DKGPhaseNone), state().Phase.Int64())
	first.InvokeFail(t, "only committee can start DKG", "startDKG", deadline)
	committee.InvokeFail(t, "invalid DKG deadline", "startDKG", 0)
	id := startDKG(t, svc, deadline)
	s := state()
	require.Equal(t, id, s.ID)
	require.Equal(t, deadline, s.Deadline.Int64())
	require.Len(t, s.Members, size)
	for i, m := range members {
		require.Equal(t, m.ScriptHash(), s.Members[i])
	}
	committee.InvokeFail(t, "DKG in progress", "startDKG", deadline)
	first.InvokeFail(t, "unexpected DKG session or phase", "submitDKGDeals", id, 0, dkgPhases[1].payload)
	first.InvokeFail(t, "invalid DKG key", "submitDKGKey", id, 0, make([]byte, 65))
	first.InvokeFail(t, "invalid DKG key", "submitDKGKey", id, 0, []byte{})
	first.InvokeFail(t, "invalid DKG response", "submitDKGResponse", id, 0, make([]byte, 98))
	first.InvokeFail(t, "invalid committee descriptor", "confirmDKG", id, 0, make([]byte, len(secretDescriptor)+1))
	first.InvokeFail(t, "invalid committee descriptor", "confirmDKG", id, 0, []byte{})

	for _, phase := range dkgPhases {
		require.Equal(t, int64(phase.id), state().Phase.Int64())
		require.Zero(t, state().Submitted.Sign())
		if phase.id == secretsharing.DKGPhaseDeals {
			phase.payload = make([]byte, threshold*65+(size-1)*113+97)
			first.InvokeFail(t, "invalid DKG deals", phase.method, id, 0, phase.payload[1:])
		}
		for _, index := range []int{-1, 1, size} {
			first.InvokeFail(t, "DKG member witness required", phase.method, id, index, phase.payload)
		}
		for i := last; i >= 0; i-- {
			inv := svc.WithSigners(members[i])
			if phase.id == secretsharing.DKGPhaseConfirmations && i == 0 {
				if size > 1 {
					inv.InvokeFail(t, "committee descriptor mismatch", phase.method, id, i, []byte("another descriptor"))
				}
				_, err := svc.TestInvoke(t, "getActiveCommittee")
				require.ErrorContains(t, err, "committee not active")
				_, err = svc.TestInvoke(t, "getCommitteeMember", secretCommittee[:], 0)
				require.ErrorContains(t, err, "committee not registered")
			}
			tx := inv.Invoke(t, nil, phase.method, id, i, phase.payload)
			events := svc.CheckHalt(t, tx).Events
			if i == 0 {
				require.Len(t, events, 1)
				assertNotificationEvent(t, events[0], "DKGPhaseChanged", id.BytesBE(), big.NewInt(int64(phase.id+1)))
			} else {
				require.Empty(t, events)
			}
			if i == last && i != 0 {
				require.Equal(t, new(big.Int).Lsh(big.NewInt(1), uint(last)), state().Submitted)
				inv.InvokeFail(t, "DKG slot already filled", phase.method, id, i, phase.payload)
			}
		}
		if phase.id < secretsharing.DKGPhaseConfirmations {
			res, err := svc.TestInvoke(t, "getDKGPacket", id, phase.id, last)
			require.NoError(t, err)
			require.Equal(t, phase.payload, itemBytes(t, res.Pop().Item()))
		}
	}
	require.Equal(t, int64(secretsharing.DKGPhaseActive), state().Phase.Int64())
	res, err := svc.TestInvoke(t, "getActiveCommittee")
	require.NoError(t, err)
	var active secretsharing.SecretsharingActiveCommittee
	require.NoError(t, active.FromStackItem(res.Pop().Item()))
	require.Equal(t, secretDescriptor, active.Descriptor)
	require.Equal(t, secretCommittee[:], active.Commitment)
	_, err = svc.TestInvoke(t, "getDKGPacket", id, secretsharing.DKGPhaseDeals, last)
	require.ErrorContains(t, err, "DKG packet not found")
	committee.InvokeFail(t, "committee already active", "startDKG", deadline)
}

func TestSecretSharingDKGRestart(t *testing.T) {
	_, svc, members, expires := deploySecretSharing(t, 7)
	committee := svc.CommitteeInvoker(svc.Hash)
	committee.InvokeFail(t, "invalid DKG deadline", "startDKG", new(big.Int).Lsh(big.NewInt(1), 64))
	committee.InvokeFail(t, "invalid DKG deadline", "startDKG", svc.TopBlock(t).Timestamp+25*60*60*1000)
	deadline := svc.TopBlock(t).Timestamp + 60_000
	old := startDKG(t, svc, int64(deadline))
	first := svc.WithSigners(members[0])
	key := dkgPhases[0].payload
	first.Invoke(t, nil, "submitDKGKey", old, 0, key)
	block := svc.NewUnsignedBlock(t)
	block.Timestamp = deadline
	require.NoError(t, svc.Chain.AddBlock(svc.SignBlock(block)))
	first.InvokeFail(t, "DKG expired", "submitDKGKey", old, 0, key)
	id := startDKG(t, svc, expires)
	require.NotEqual(t, old, id)
	first.InvokeFail(t, "unexpected DKG session or phase", "submitDKGKey", old, 0, key)
	_, err := svc.TestInvoke(t, "getDKGPacket", old, secretsharing.DKGPhaseKeys, 0)
	require.ErrorContains(t, err, "invalid DKG packet slot")
	_, err = svc.TestInvoke(t, "getDKGPacket", id, secretsharing.DKGPhaseKeys, 0)
	require.ErrorContains(t, err, "DKG packet not found")
	first.Invoke(t, nil, "submitDKGKey", id, 0, key)
}
