package tests

import (
	"math/big"
	"path"
	"slices"
	"testing"

	"github.com/nspcc-dev/neo-go/pkg/core/native/nativenames"
	"github.com/nspcc-dev/neo-go/pkg/crypto/keys"
	"github.com/nspcc-dev/neo-go/pkg/neotest"
	"github.com/nspcc-dev/neo-go/pkg/smartcontract"
	"github.com/nspcc-dev/neo-go/pkg/util"
	"github.com/nspcc-dev/neo-go/pkg/vm/stackitem"
	"github.com/nspcc-dev/neo-go/pkg/wallet"
	"github.com/stretchr/testify/require"
)

const neofsPath = "../contracts/neofs"

func deployNeoFSContract(t *testing.T, e *neotest.Executor, notaryDisabled bool, addrProc util.Uint160,
	pubs keys.PublicKeys, config ...any) util.Uint160 {
	args := make([]any, 5)
	args[0] = notaryDisabled
	args[1] = addrProc

	arr := make([]any, len(pubs))
	for i := range pubs {
		arr[i] = pubs[i].Bytes()
	}
	args[2] = arr
	args[3] = config

	c := neotest.CompileFile(t, e.Validator.ScriptHash(), neofsPath, path.Join(neofsPath, "config.yml"))
	e.DeployContract(t, c, args)
	return c.Hash
}

func newNeoFSInvoker(t *testing.T, n int, config ...any) (*neotest.ContractInvoker, neotest.Signer, keys.PublicKeys) {
	e := newExecutor(t)

	accounts := make([]*wallet.Account, n)
	for i := range accounts {
		acc, err := wallet.NewAccount()
		require.NoError(t, err)

		accounts[i] = acc
	}

	slices.SortFunc(accounts, func(a, b *wallet.Account) int {
		return a.PublicKey().Cmp(b.PublicKey())
	})

	pubs := make(keys.PublicKeys, n)
	for i := range accounts {
		pubs[i] = accounts[i].PrivateKey().PublicKey()
	}

	m := smartcontract.GetMajorityHonestNodeCount(len(accounts))
	for i := range accounts {
		require.NoError(t, accounts[i].ConvertMultisig(m, pubs.Copy()))
	}

	alphabet := neotest.NewMultiSigner(accounts...)
	h := deployNeoFSContract(t, e, false, util.Uint160{}, pubs, config...)

	gasHash, err := e.Chain.GetNativeContractScriptHash(nativenames.Gas)
	require.NoError(t, err)

	vc := e.CommitteeInvoker(gasHash).WithSigners(e.Validator)
	vc.Invoke(t, true, "transfer",
		e.Validator.ScriptHash(), alphabet.ScriptHash(),
		int64(10_0000_0000), nil)

	return e.CommitteeInvoker(h).WithSigners(alphabet), alphabet, pubs
}

func TestNeoFS_AlphabetList(t *testing.T) {
	const alphabetSize = 4

	e, _, pubs := newNeoFSInvoker(t, alphabetSize)
	arr := make([]stackitem.Item, len(pubs))
	for i := range arr {
		arr[i] = stackitem.NewStruct([]stackitem.Item{
			stackitem.NewByteArray(pubs[i].Bytes()),
		})
	}

	e.Invoke(t, stackitem.NewArray(arr), "alphabetList")
}

func TestNeoFS_Withdraw(t *testing.T) {
	const (
		alphabetSize = 4
		withdrawFee  = int64(1_0000_0000)
	)

	e, _, _ := newNeoFSInvoker(t, alphabetSize, "WithdrawFee", withdrawFee)
	user := e.NewAccount(t)
	userHash := user.ScriptHash()
	userInv := e.WithSigners(user)

	gasInv := e.CommitteeInvoker(e.NativeHash(t, nativenames.Gas))
	var procHash util.Uint160

	userInv.InvokeFail(t, "non positive amount number", "withdraw", userHash, -1)
	userInv.InvokeFail(t, "non positive amount number", "withdraw", userHash, 0)

	gasInv.Invoke(t, int64(0), "balanceOf", procHash)

	txHash := userInv.Invoke(t, stackitem.Null{}, "withdraw", userHash, 1)
	res := e.GetTxExecResult(t, txHash)
	require.Len(t, res.Events, 2)
	assertNotificationEvent(t, res.Events[0], "Transfer", userHash[:], procHash[:], big.NewInt(withdrawFee))
	assertNotificationEvent(t, res.Events[1], "Withdraw", userHash[:], big.NewInt(1_0000_0000), txHash[:])

	gasInv.Invoke(t, withdrawFee, "balanceOf", procHash)
}

func TestNeoFS_SetConfigNotaryDisabled(t *testing.T) {
	setup := func(t *testing.T, n int) (*neotest.ContractInvoker, []neotest.Signer) {
		e := newExecutor(t)

		signers := make([]neotest.Signer, n)
		pubs := make(keys.PublicKeys, n)
		for i := range n {
			signers[i] = e.NewAccount(t)
			pubs[i] = signers[i].(neotest.SingleSigner).Account().PublicKey()
		}

		h := deployNeoFSContract(t, e, true, util.Uint160{}, pubs)
		return e.CommitteeInvoker(h), signers
	}

	t.Run("single alphabet", func(t *testing.T) {
		inv, alphabet := setup(t, 1)
		nonAlpha := inv.NewAccount(t)

		id := []byte{1}
		key := []byte("TestKey")
		val := []byte("TestVal")

		inv.WithSigners(nonAlpha).InvokeFail(t, "this method must be invoked by alphabet", "setConfig", id, key, val)
		inv.Invoke(t, stackitem.Null{}, "config", key)

		txHash := inv.WithSigners(alphabet[0]).Invoke(t, stackitem.Null{}, "setConfig", id, key, val)
		res := inv.GetTxExecResult(t, txHash)
		require.Len(t, res.Events, 1)
		assertNotificationEvent(t, res.Events[0], "SetConfig", id, key, val)

		inv.Invoke(t, val, "config", key)
	})

	t.Run("multi alphabet", func(t *testing.T) {
		inv, alphabet := setup(t, 4)
		nonAlpha := inv.NewAccount(t)

		id := []byte{2}
		key := []byte("TestKey")
		val := []byte("TestVal")

		inv.WithSigners(nonAlpha).InvokeFail(t, "this method must be invoked by alphabet", "setConfig", id, key, val)

		for i := range 2 {
			txHash := inv.WithSigners(alphabet[i]).Invoke(t, stackitem.Null{}, "setConfig", id, key, val)
			require.Empty(t, inv.GetTxExecResult(t, txHash).Events)
			inv.Invoke(t, stackitem.Null{}, "config", key)
		}

		txHash := inv.WithSigners(alphabet[2]).Invoke(t, stackitem.Null{}, "setConfig", id, key, val)
		res := inv.GetTxExecResult(t, txHash)
		require.Len(t, res.Events, 1)
		assertNotificationEvent(t, res.Events[0], "SetConfig", id, key, val)

		inv.Invoke(t, val, "config", key)
	})
}
