package tests

import (
	"path"
	"testing"

	"github.com/nspcc-dev/neo-go/pkg/core/native/nativenames"
	"github.com/nspcc-dev/neo-go/pkg/crypto/keys"
	"github.com/nspcc-dev/neo-go/pkg/neotest"
	"github.com/nspcc-dev/neo-go/pkg/util"
	"github.com/nspcc-dev/neo-go/pkg/vm/stackitem"
	"github.com/nspcc-dev/neo-go/pkg/wallet"
	"github.com/nspcc-dev/neofs-contract/rpc/secretsharing"
	"github.com/stretchr/testify/require"
)

const (
	secretSharingPath = "../contracts/secretsharing"
	secretGroup       = "secretgroup.com"
	groupLifetime     = int64(3600) // seconds
	secretCommittee   = "0123456789abcdef0123456789abcdef"
)

func newSecretSharing(t *testing.T) (nns, service *neotest.ContractInvoker, issuer neotest.Signer, expires int64) {
	t.Helper()
	nns = newNNSInvoker(t, true)
	nns.Invoke(t, true, "register", secretGroup, nns.CommitteeHash, "ops@example.org", 101, 102, groupLifetime, 104)
	expires = int64(nns.TopBlock(t).Timestamp) + groupLifetime*1000
	issuer = nns.NewAccount(t)
	ctr := neotest.CompileFile(t, nns.Validator.ScriptHash(), secretSharingPath, path.Join(secretSharingPath, "config.yml"))
	nns.DeployContract(t, ctr, nil)
	members := []any{issuer.ScriptHash(), nns.Validator.ScriptHash()}
	nns.CommitteeInvoker(ctr.Hash).Invoke(t, nil, "registerCommittee", []byte(secretCommittee), members)
	return nns, nns.NewInvoker(ctr.Hash), issuer, expires
}

func TestSecretSharingRecordPolicy(t *testing.T) {
	nns, svc, issuer, expires := newSecretSharing(t)
	writer := svc.WithSigners(issuer)
	nonce := [16]byte{}
	id := secretsharing.RecordID(issuer.ScriptHash(), nonce)
	ciphertext, capsule, committee := []byte{1}, []byte{2}, []byte(secretCommittee)
	b := nns.NewAccount(t).(neotest.SingleSigner).Account().PrivateKey()
	nns.Invoke(t, nil, "addNeoRecord", secretGroup, b.GetScriptHash())
	read := func(t *testing.T) error {
		_, err := svc.TestInvoke(t, "getThreshold", id[:], b.GetScriptHash(), b.PublicKey().Bytes())
		return err
	}

	t.Run("creation checks", func(t *testing.T) {
		otherNonce := [16]byte{3}
		outsider := svc.WithSigners(nns.NewAccount(t))
		outsider.InvokeFail(t, "issuer witness required", "createThreshold", otherNonce[:], issuer.ScriptHash(), secretGroup, expires, ciphertext, capsule, committee)
		writer.InvokeFail(t, "invalid recovery metadata", "createThreshold", otherNonce[:], issuer.ScriptHash(), secretGroup, expires, ciphertext, []byte{}, committee)
		writer.InvokeFail(t, "committee not registered", "createThreshold", otherNonce[:], issuer.ScriptHash(), secretGroup, expires, ciphertext, capsule, make([]byte, 32))
		writer.InvokeFail(t, "token not found", "createThreshold", otherNonce[:], issuer.ScriptHash(), "missing.com", expires, ciphertext, capsule, committee)
		writer.Invoke(t, nil, "createThreshold", otherNonce[:], issuer.ScriptHash(), secretGroup, expires, ciphertext, capsule, committee)
		writer.InvokeFail(t, "record already exists", "createThreshold", otherNonce[:], issuer.ScriptHash(), secretGroup, expires, ciphertext, capsule, committee)
	})

	t.Run("deadline cannot exceed domain expiration", func(t *testing.T) {
		writer.InvokeFail(t, "deadline exceeds domain expiration", "createThreshold", nonce[:], issuer.ScriptHash(), secretGroup, expires+1, ciphertext, capsule, committee)
	})

	t.Run("only expired records can be pruned", func(t *testing.T) {
		janitor := svc.WithSigners(nns.NewAccount(t))
		deadline := svc.TopBlock(t).Timestamp + 10_000
		writer.Invoke(t, nil, "createThreshold", nonce[:], issuer.ScriptHash(), secretGroup, deadline, ciphertext, capsule, committee)
		janitor.InvokeFail(t, "record not expired", "pruneRecord", id[:])
		block := svc.NewUnsignedBlock(t)
		block.Timestamp = deadline - 2 // TestInvoke uses the preceding block's timestamp plus one.
		require.NoError(t, svc.Chain.AddBlock(svc.SignBlock(block)))
		require.NoError(t, read(t))
		block = svc.NewUnsignedBlock(t)
		block.Timestamp = deadline - 1
		require.NoError(t, svc.Chain.AddBlock(svc.SignBlock(block)))
		require.ErrorContains(t, read(t), "record expired")

		// A non-issuer can prune the payload, but even the issuer cannot reuse its ID.
		janitor.Invoke(t, nil, "pruneRecord", id[:])
		require.ErrorContains(t, read(t), "record not found")
		janitor.InvokeFail(t, "record not found", "pruneRecord", id[:])
		writer.InvokeFail(t, "record already exists", "createThreshold", nonce[:], issuer.ScriptHash(), secretGroup, expires, ciphertext, capsule, committee)
		reserved := false
		for _, v := range contractStorageItems(t, svc.Executor, svc.Hash, append([]byte{1}, id[:]...)) {
			reserved = true
			require.Empty(t, v, "only the reservation should remain in storage")
		}
		require.True(t, reserved)
	})

	t.Run("domain owner change blocks access", func(t *testing.T) {
		nonce[0] = 1
		id = secretsharing.RecordID(issuer.ScriptHash(), nonce)
		writer.Invoke(t, nil, "createThreshold", nonce[:], issuer.ScriptHash(), secretGroup, expires, ciphertext, capsule, committee)
		require.NoError(t, read(t))
		newOwner := nns.NewAccount(t)
		nns.Invoke(t, true, "transfer", newOwner.ScriptHash(), secretGroup, nil)
		nns.Invoke(t, true, "hasNeoRecord", secretGroup, b.GetScriptHash())
		require.ErrorContains(t, read(t), "unexpected domain owner")
	})
}

func TestSecretSharingIndependentIssuers(t *testing.T) {
	nns, svc, first, expires := newSecretSharing(t)
	second := nns.NewAccount(t)
	const secondGroup = "secondgroup.com"
	nns.Invoke(t, true, "register", secondGroup, nns.CommitteeHash, "ops@example.org", 101, 102, groupLifetime, 104)
	gate := nns.NewAccount(t).(neotest.SingleSigner).Account().PrivateKey()
	nns.Invoke(t, nil, "addNeoRecord", secretGroup, gate.GetScriptHash())
	nonce, ciphertext, capsule, committee := [16]byte{1}, []byte{1}, []byte{2}, []byte(secretCommittee)
	svc.WithSigners(first).Invoke(t, nil, "createThreshold", nonce[:], first.ScriptHash(), secretGroup, expires, ciphertext, capsule, committee)
	svc.WithSigners(second).Invoke(t, nil, "createThreshold", nonce[:], second.ScriptHash(), secondGroup, expires, ciphertext, capsule, committee)
	firstID := secretsharing.RecordID(first.ScriptHash(), nonce)
	secondID := secretsharing.RecordID(second.ScriptHash(), nonce)
	require.NotEqual(t, firstID, secondID)
	_, err := svc.TestInvoke(t, "getThreshold", firstID[:], gate.GetScriptHash(), gate.PublicKey().Bytes())
	require.NoError(t, err)
	_, err = svc.TestInvoke(t, "getThreshold", secondID[:], gate.GetScriptHash(), gate.PublicKey().Bytes())
	require.ErrorContains(t, err, "recipient is not a member")
	nns.Invoke(t, nil, "addNeoRecord", secondGroup, gate.GetScriptHash())
	_, err = svc.TestInvoke(t, "getThreshold", secondID[:], gate.GetScriptHash(), gate.PublicKey().Bytes())
	require.NoError(t, err)
}

func TestSecretSharingShareRequests(t *testing.T) {
	nns, svc, issuer, expires := newSecretSharing(t)
	recipient := nns.NewAccount(t).(neotest.SingleSigner)
	address, pub := recipient.ScriptHash(), recipient.Account().PublicKey().Bytes()
	client := svc.WithSigners(recipient)
	responder := svc.WithSigners(issuer)
	otherResponder := svc.WithSigners(nns.Validator)
	nonce := [16]byte{1}
	id := secretsharing.RecordID(issuer.ScriptHash(), nonce)
	responder.Invoke(t, nil, "createThreshold", nonce[:], issuer.ScriptHash(), secretGroup, expires, []byte{1}, []byte{2}, []byte(secretCommittee))

	t.Run("committee roster is authorized and immutable", func(t *testing.T) {
		committee := svc.CommitteeInvoker(svc.Hash)
		members := []any{issuer.ScriptHash(), recipient.ScriptHash()}
		client.InvokeFail(t, "only committee can register a roster", "registerCommittee", make([]byte, 32), members)
		committee.InvokeFail(t, "duplicate committee member", "registerCommittee", make([]byte, 32), []any{members[0], members[0]})
		committee.InvokeFail(t, "committee already registered", "registerCommittee", []byte(secretCommittee), members)
	})

	t.Run("read committee members without a witness", func(t *testing.T) {
		for index, member := range []neotest.Signer{issuer, nns.Validator} {
			res, err := client.TestInvoke(t, "getCommitteeMember", []byte(secretCommittee), index)
			require.NoError(t, err)
			require.Equal(t, member.ScriptHash().BytesBE(), itemBytes(t, res.Pop().Item()))
		}
		for _, index := range []int{-1, 2} {
			_, err := client.TestInvoke(t, "getCommitteeMember", []byte(secretCommittee), index)
			require.ErrorContains(t, err, "invalid committee member index")
		}
		_, err := client.TestInvoke(t, "getCommitteeMember", make([]byte, 32), 0)
		require.ErrorContains(t, err, "committee not registered")
	})

	client.InvokeFail(t, "recipient is not a member", "requestShare", id[:], address, pub)
	nns.Invoke(t, nil, "addNeoRecord", secretGroup, address)
	responder.InvokeFail(t, "recipient witness required", "requestShare", id[:], address, pub)
	client.InvokeFail(t, "recipient key mismatch", "requestShare", id[:], issuer.ScriptHash(), pub)

	requestShare := func(t *testing.T) (util.Uint256, uint64) {
		t.Helper()
		tx := client.PrepareInvoke(t, "requestShare", id[:], address, pub)
		client.AddBlockCheckHalt(t, tx)
		return tx.Hash(), client.TopBlock(t).Timestamp + 5*60*1000
	}
	t.Run("request stores its parameters and emits an event", func(t *testing.T) {
		requestID, deadline := requestShare(t)
		result := client.CheckHalt(t, requestID)
		require.Len(t, result.Events, 1)
		assertNotificationEvent(t, result.Events[0], "ShareRequested", requestID.BytesBE())
		res, err := client.TestInvoke(t, "getShareRequest", requestID)
		require.NoError(t, err)
		var request secretsharing.SecretsharingShareRequest
		require.NoError(t, request.FromStackItem(res.Pop().Item()))
		require.Equal(t, id[:], request.RecordID)
		require.Equal(t, address, request.Recipient)
		require.Equal(t, pub, request.PublicKey.Bytes())
		require.Equal(t, deadline, request.Deadline.Uint64())
		client.Invoke(t, []any{}, "getShares", requestID)
	})

	first, second := []byte{1, 2}, []byte{3, 4}
	t.Run("only the registered signer can submit at its index", func(t *testing.T) {
		requestID, _ := requestShare(t)
		client.InvokeFail(t, "share issuer witness required", "submitShare", requestID, 0, first)
		otherResponder.InvokeFail(t, "share issuer witness required", "submitShare", requestID, 0, first)
		responder.InvokeFail(t, "share issuer witness required", "submitShare", requestID, 2, first)
		responder.InvokeFail(t, "invalid encrypted share size", "submitShare", requestID, 0, make([]byte, 1025))
		otherResponder.Invoke(t, nil, "submitShare", requestID, 1, second)
		client.Invoke(t, true, "hasShare", requestID, 1)
		client.Invoke(t, false, "hasShare", requestID, 0)
		otherResponder.InvokeFail(t, "share already submitted", "submitShare", requestID, 1, first)
	})

	t.Run("authorization is checked again on submission", func(t *testing.T) {
		requestID, _ := requestShare(t)
		otherResponder.Invoke(t, nil, "submitShare", requestID, 1, second)
		nns.Invoke(t, nil, "deleteNeoRecord", secretGroup, address)
		responder.InvokeFail(t, "recipient is not a member", "submitShare", requestID, 0, first)
		nns.Invoke(t, nil, "addNeoRecord", secretGroup, address)
		responder.Invoke(t, nil, "submitShare", requestID, 0, first)
		client.Invoke(t, []any{stackitem.NewBuffer(first), stackitem.NewBuffer(second)}, "getShares", requestID)
	})

	t.Run("only expired requests can be pruned", func(t *testing.T) {
		requestID, deadline := requestShare(t)
		responder.Invoke(t, nil, "submitShare", requestID, 0, first)
		otherResponder.Invoke(t, nil, "submitShare", requestID, 1, second)
		client.InvokeFail(t, "request not expired", "pruneShareRequest", requestID)
		block := svc.NewUnsignedBlock(t)
		block.Timestamp = deadline
		require.NoError(t, svc.Chain.AddBlock(svc.SignBlock(block)))
		responder.InvokeFail(t, "request expired", "submitShare", requestID, 0, first)
		client.Invoke(t, nil, "pruneShareRequest", requestID)
		client.Invoke(t, false, "hasShare", requestID, 1)
		client.InvokeFail(t, "request not found", "getShares", requestID)
		for range contractStorageItems(t, svc.Executor, svc.Hash, append([]byte{4}, requestID.BytesBE()...)) {
			t.Fatal("pruning left an encrypted share in storage")
		}
	})
}

func TestSecretSharingNNSQuorum(t *testing.T) {
	e := newExecutor(t)
	nns := e.CommitteeInvoker(deployDefaultNNS(t, e))
	const group = "threshold-gates.neofs"
	members := make([]*wallet.Account, 7)
	pubs := make(keys.PublicKeys, len(members))
	for j := range members {
		acc, err := wallet.NewAccount()
		require.NoError(t, err)
		members[j], pubs[j] = acc, acc.PublicKey()
	}
	for _, acc := range members {
		require.NoError(t, acc.ConvertMultisig(5, pubs))
	}
	quorum := neotest.NewMultiSigner(members...)
	e.ValidatorInvoker(e.NativeHash(t, nativenames.Gas)).Invoke(t, true, "transfer", e.Validator.ScriptHash(), quorum.ScriptHash(), int64(100_0000_0000), nil)
	owner := nns.WithSigners(quorum)
	owner.Invoke(t, true, "register", group, quorum.ScriptHash(), "ops@example.org", 101, 102, 3_600, 104)
	morph, b := nns.NewAccount(t), nns.NewAccount(t)
	nns.WithSigners(morph).InvokeFail(t, "not witnessed by admin", "addNeoRecord", group, b.ScriptHash())
	tx := owner.PrepareInvoke(t, "addNeoRecord", group, b.ScriptHash())
	four := tx.Copy()
	four.Scripts[0].InvocationScript = four.Scripts[0].InvocationScript[:4*(keys.SignatureLen+2)]
	require.Error(t, e.Chain.VerifyTx(four))
	require.NoError(t, e.Chain.VerifyTx(tx))
	e.AddBlockCheckHalt(t, tx)
	nns.Invoke(t, true, "hasNeoRecord", group, b.ScriptHash())
}
