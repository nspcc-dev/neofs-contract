package tests

import (
	"bytes"
	"crypto/elliptic"
	"encoding/hex"
	"fmt"
	"math/big"
	"path"
	"slices"
	"testing"

	"github.com/nspcc-dev/neo-go/pkg/core/interop/storage"
	"github.com/nspcc-dev/neo-go/pkg/core/transaction"
	"github.com/nspcc-dev/neo-go/pkg/crypto/keys"
	"github.com/nspcc-dev/neo-go/pkg/neotest"
	"github.com/nspcc-dev/neo-go/pkg/util"
	"github.com/nspcc-dev/neo-go/pkg/vm"
	"github.com/nspcc-dev/neo-go/pkg/vm/stackitem"
	"github.com/nspcc-dev/neofs-contract/common"
	"github.com/nspcc-dev/neofs-contract/contracts/balance/balanceconst"
	"github.com/nspcc-dev/neofs-contract/contracts/container/containerconst"
	statisticsrpc "github.com/nspcc-dev/neofs-contract/rpc/statistics"
	cid "github.com/nspcc-dev/neofs-sdk-go/container/id"
	"github.com/nspcc-dev/neofs-sdk-go/user"
	"github.com/stretchr/testify/require"
)

const statisticsPath = "../contracts/statistics"

func deployStatisticsContract(t *testing.T, e *neotest.Executor) util.Uint160 {
	c := neotest.CompileFile(t, e.CommitteeHash, statisticsPath, path.Join(statisticsPath, "config.yml"))
	e.DeployContract(t, c, nil)
	regContractNNS(t, e, "statistics", c.Hash)
	return c.Hash
}

// Returned invokers are for statistics, container, balance, and netmap contracts.
func newStatisticsInvoker(t *testing.T) (*neotest.ContractInvoker, *neotest.ContractInvoker, *neotest.ContractInvoker, *neotest.ContractInvoker) {
	e := newExecutor(t)

	nnsHash := deployDefaultNNS(t, e)
	netmapHash := deployNetmapContract(t, e,
		containerconst.RegistrationFeeKey, int64(containerFee),
		containerconst.AliasFeeKey, int64(containerAliasFee),
		containerconst.EpochDurationKey, int64(epochDuration),
		balanceconst.BasicIncomeRateKey, int64(basicIncomeRate),
	)
	balanceHash := deployBalanceContract(t, e)
	deployProxyContract(t, e)
	containerHash := deployContainerContract(t, e, &netmapHash, &balanceHash, &nnsHash)
	statisticsHash := deployStatisticsContract(t, e)

	return e.CommitteeInvoker(statisticsHash), e.CommitteeInvoker(containerHash), e.CommitteeInvoker(balanceHash), e.CommitteeInvoker(netmapHash)
}

func parseStatisticsNodeReports(t *testing.T, stack *vm.Stack) []statisticsrpc.StatisticsContainerNodeReport {
	var res []statisticsrpc.StatisticsContainerNodeReport

	it := stack.Pop().Value().(*storage.Iterator)
	for it.Next() {
		var r statisticsrpc.StatisticsContainerNodeReport
		require.NoError(t, r.FromStackItem(it.Value()))
		res = append(res, r)
	}

	return res
}

func parseStatisticsBillingStats(t *testing.T, stack *vm.Stack) []statisticsrpc.StatisticsContainerEpochBillingStat {
	var res []statisticsrpc.StatisticsContainerEpochBillingStat

	it := stack.Pop().Value().(*storage.Iterator)
	for it.Next() {
		var r statisticsrpc.StatisticsContainerEpochBillingStat
		require.NoError(t, r.FromStackItem(it.Value()))
		res = append(res, r)
	}

	return res
}

// invokeCalledByEntry invokes the method with signers limited to the
// CalledByEntry witness scope, so their witness is not passed to other contracts.
func invokeCalledByEntry(t *testing.T, c *neotest.ContractInvoker, method string, args ...any) {
	tx := c.NewUnsignedTx(t, c.Hash, method, args...)
	for _, s := range c.Signers {
		tx.Signers = append(tx.Signers, transaction.Signer{Account: s.ScriptHash(), Scopes: transaction.CalledByEntry})
	}
	neotest.AddNetworkFee(t, c.Chain, tx, c.Signers...)
	c.AddSystemFee(tx, -1)
	for _, s := range c.Signers {
		require.NoError(t, s.SignTx(c.Chain.GetConfig().Magic, tx))
	}

	c.AddNewBlock(t, tx)
	c.CheckHalt(t, tx.Hash())
}

func TestStatisticsCleanupFromContainer(t *testing.T) {
	stI, cntI, balI, _ := newStatisticsInvoker(t)

	node := newStorageNode(t, cntI)
	owner := cntI.NewAccount(t)
	ownerSH := owner.ScriptHash()
	ownerAddr := user.NewFromScriptHash(ownerSH)
	cnr := newTestContainer(owner)
	balanceMint(t, balI, ownerSH, containerFee, []byte{})
	cntI.Invoke(t, cnr.id[:], "createV2", cnr.structure, cnr.invocationScript, cnr.verificationScript, cnr.sessionToken)
	cntI.Invoke(t, stackitem.Null{}, "addNextEpochNodes", cnr.id[:], 0, []any{node.pub})
	cntI.Invoke(t, stackitem.Null{}, "commitContainerListUpdate", cnr.id[:], []uint8{1})

	stI.WithSigners(node.signer).Invoke(t, stackitem.Null{}, "putContainerReport", cnr.id[:], 100, 1, node.pub)
	stI.Invoke(t, 100, "getTakenSpaceByUser", ownerAddr[:])

	t.Run("node leaves container", func(t *testing.T) {
		invokeCalledByEntry(t, cntI, "commitContainerListUpdate", cnr.id[:], []uint8{})
		stI.Invoke(t, 0, "getTakenSpaceByUser", ownerAddr[:])
	})

	t.Run("container removal", func(t *testing.T) {
		invokeCalledByEntry(t, cntI, "remove", cnr.id[:], nil, nil, nil)
		stI.InvokeFail(t, containerconst.ErrorDeleted, "containerQuota", cnr.id[:])
	})
}

func TestStatisticsReports(t *testing.T) {
	stI, cntI, balI, nmI := newStatisticsInvoker(t)
	stI.Invoke(t, 2, "migrationState")

	nodes := []testNodeInfo{
		newStorageNode(t, cntI),
		newStorageNode(t, cntI),
		newStorageNode(t, cntI),
	}
	slices.SortFunc(nodes, func(a, b testNodeInfo) int {
		keyA, err := keys.NewPublicKeyFromBytes(a.pub, elliptic.P256())
		require.NoError(t, err)
		keyB, err := keys.NewPublicKeyFromBytes(b.pub, elliptic.P256())
		require.NoError(t, err)

		return bytes.Compare(keyA.GetScriptHash().BytesBE(), keyB.GetScriptHash().BytesBE())
	})

	nodesKeys := make([]any, 0, len(nodes))
	for _, node := range nodes {
		nodesKeys = append(nodesKeys, node.pub)
	}

	cnt := addContainerWithNodes(t, cntI, balI, nodesKeys)

	t.Run("must be witnessed by key in the argument", func(t *testing.T) {
		stI.WithSigners(nodes[1].signer).InvokeFail(t, common.ErrWitnessFailed, "putContainerReport",
			cnt.id[:], int64(123), int64(456), nodes[0].pub)
	})

	t.Run("nonexistent container", func(t *testing.T) {
		missing := randomBytes(32)
		stI.WithSigners(nodes[0].signer).InvokeFail(t, containerconst.NotFoundError, "putContainerReport",
			missing, int64(123), int64(456), nodes[0].pub)
		stI.InvokeFail(t, containerconst.NotFoundError, "getContainerNodeReportSummary", missing)
		stI.InvokeFail(t, containerconst.NotFoundError, "getContainerReportByNode", missing, nodes[0].pub)
		stI.InvokeFail(t, containerconst.NotFoundError, "getContainerReportByAccount", missing, nodes[0].signer.ScriptHash())
		stI.InvokeFail(t, containerconst.NotFoundError, "getContainerBillingStatByNode", missing, nodes[0].pub)
	})

	t.Run("not a container node", func(t *testing.T) {
		notNode := cntI.NewAccount(t)
		notNodePub := notNode.(neotest.SingleSigner).Account().PrivateKey().PublicKey().Bytes()
		expErr := fmt.Sprintf("method must be invoked by storage node from container: cid %s, pubKey %s, epoch 0",
			cid.ID(cnt.id).String(), hex.EncodeToString(notNodePub))
		stI.WithSigners(notNode).InvokeFail(t, expErr, "putContainerReport",
			cnt.id[:], int64(123), int64(456), notNodePub)
	})

	t.Run("max number of reports", func(t *testing.T) {
		for range 3 {
			stI.WithSigners(nodes[0].signer).Invoke(t, stackitem.Null{}, "putContainerReport",
				cnt.id[:], int64(123), int64(456), nodes[0].pub)
		}

		expErr := fmt.Sprintf("max number of reports (3) reached: cid %s, pubKey %s, epoch 0",
			cid.ID(cnt.id).String(), hex.EncodeToString(nodes[0].pub))
		stI.WithSigners(nodes[0].signer).InvokeFail(t, expErr, "putContainerReport",
			cnt.id[:], int64(123), int64(456), nodes[0].pub)

		nmI.Invoke(t, stackitem.Null{}, "newEpoch", int64(1))
		stI.WithSigners(nodes[0].signer).Invoke(t, stackitem.Null{}, "putContainerReport",
			cnt.id[:], int64(123), int64(456), nodes[0].pub)
	})

	t.Run("summaries and per-node queries", func(t *testing.T) {
		anotherCnr := addContainerWithNodes(t, cntI, balI, nodesKeys)

		res, err := stI.TestInvoke(t, "getContainerNodeReportSummary", anotherCnr.id[:])
		require.NoError(t, err)
		var summ statisticsrpc.StatisticsContainerNodeReportSummary
		require.NoError(t, summ.FromStackItem(res.Pop().Item()))
		require.Zero(t, summ.ContainerSize.Int64())
		require.Zero(t, summ.NumberOfObjects.Int64())

		stI.WithSigners(nodes[0].signer).Invoke(t, stackitem.Null{}, "putContainerReport",
			anotherCnr.id[:], int64(1234), int64(56), nodes[0].pub)
		stI.WithSigners(nodes[1].signer).Invoke(t, stackitem.Null{}, "putContainerReport",
			anotherCnr.id[:], int64(4321), int64(78), nodes[1].pub)

		res, err = stI.TestInvoke(t, "getContainerNodeReportSummary", anotherCnr.id[:])
		require.NoError(t, err)
		require.NoError(t, summ.FromStackItem(res.Pop().Item()))
		require.Equal(t, int64(1234+4321), summ.ContainerSize.Int64())
		require.Equal(t, int64(56+78), summ.NumberOfObjects.Int64())

		for _, method := range []string{"getContainerReportByNode", "getContainerReportByAccount"} {
			if method == "getContainerReportByNode" {
				res, err = stI.TestInvoke(t, method, anotherCnr.id[:], nodes[0].pub)
			} else {
				res, err = stI.TestInvoke(t, method, anotherCnr.id[:], nodes[0].signer.ScriptHash())
			}
			require.NoError(t, err)
			var rep statisticsrpc.StatisticsContainerNodeReport
			require.NoError(t, rep.FromStackItem(res.Pop().Item()))
			require.Equal(t, nodes[0].pub, rep.PublicKey.Bytes())
			require.Equal(t, int64(1234), rep.ContainerSize.Int64())
			require.Equal(t, int64(56), rep.NumberOfObjects.Int64())
			require.Equal(t, int64(1), rep.NumberOfReports.Int64())
		}

		stI.InvokeFail(t, "invalid account", "getContainerReportByAccount", anotherCnr.id[:], []byte{1, 2, 3})

		res, err = stI.TestInvoke(t, "getContainerBillingStatByNode", anotherCnr.id[:], nodes[0].pub)
		require.NoError(t, err)
		var bs statisticsrpc.StatisticsContainerEpochBillingStat
		require.NoError(t, bs.FromStackItem(res.Pop().Item()))
		require.Equal(t, nodes[0].signer.ScriptHash(), bs.Account)
		require.Equal(t, int64(1234+56*(16<<10)), bs.LatestContainerSize.Int64())

		res, err = stI.TestInvoke(t, "iterateContainerReports", anotherCnr.id[:])
		require.NoError(t, err)
		reps := parseStatisticsNodeReports(t, res)
		require.Len(t, reps, 2)

		res, err = stI.TestInvoke(t, "iterateContainerBillingStats", anotherCnr.id[:])
		require.NoError(t, err)
		stats := parseStatisticsBillingStats(t, res)
		require.Len(t, stats, 2)

		cntI.Invoke(t, stackitem.Null{}, "remove", anotherCnr.id[:], nil, nil, nil)
		res, err = stI.TestInvoke(t, "iterateContainerReports", anotherCnr.id[:])
		require.NoError(t, err)
		require.Empty(t, parseStatisticsNodeReports(t, res))
		res, err = stI.TestInvoke(t, "iterateContainerBillingStats", anotherCnr.id[:])
		require.NoError(t, err)
		require.Empty(t, parseStatisticsBillingStats(t, res))
	})

	t.Run("user taken space and netmap updates", func(t *testing.T) {
		ownerAcc := cntI.NewAccount(t)
		ownerSH := ownerAcc.ScriptHash()
		owner := user.NewFromScriptHash(ownerSH)

		cnr := newTestContainer(ownerAcc)
		balanceMint(t, balI, ownerSH, containerFee, []byte{})
		cntI.Invoke(t, cnr.id[:], "createV2", cnr.structure, cnr.invocationScript, cnr.verificationScript, cnr.sessionToken)
		cntI.Invoke(t, stackitem.Null{}, "addNextEpochNodes", cnr.id[:], 0, nodesKeys)
		cntI.Invoke(t, stackitem.Null{}, "commitContainerListUpdate", cnr.id[:], []uint8{uint8(len(nodesKeys))})

		stI.WithSigners(nodes[0].signer).Invoke(t, stackitem.Null{}, "putContainerReport", cnr.id[:], 1000, 10, nodes[0].pub)
		stI.WithSigners(nodes[1].signer).Invoke(t, stackitem.Null{}, "putContainerReport", cnr.id[:], 2000, 20, nodes[1].pub)
		stI.Invoke(t, stackitem.Make(3000), "getTakenSpaceByUser", owner[:])

		// Remove node[1] from container list: its report and space should be subtracted.
		cntI.Invoke(t, stackitem.Null{}, "addNextEpochNodes", cnr.id[:], 0, []any{nodes[0].pub})
		cntI.Invoke(t, stackitem.Null{}, "commitContainerListUpdate", cnr.id[:], []uint8{1})
		stI.Invoke(t, stackitem.Make(1000), "getTakenSpaceByUser", owner[:])

		res, err := stI.TestInvoke(t, "getContainerNodeReportSummary", cnr.id[:])
		require.NoError(t, err)
		var summ statisticsrpc.StatisticsContainerNodeReportSummary
		require.NoError(t, summ.FromStackItem(res.Pop().Item()))
		require.Equal(t, int64(1000), summ.ContainerSize.Int64())
		require.Equal(t, int64(10), summ.NumberOfObjects.Int64())

		// Container removal clears summary and decrements user space to 0.
		cntI.Invoke(t, stackitem.Null{}, "remove", cnr.id[:], nil, nil, nil)
		stI.Invoke(t, stackitem.Make(0), "getTakenSpaceByUser", owner[:])
	})

	t.Run("billing epoch average", func(t *testing.T) {
		const objsNumber = 100
		const epochDur = 100
		nmI.Invoke(t, stackitem.Null{}, "setConfig", []byte{}, containerconst.EpochDurationKey, epochDur)

		cnr := addContainerWithNodes(t, cntI, balI, nodesKeys)
		stI.WithSigners(nodes[0].signer).Invoke(t, stackitem.Null{}, "putContainerReport", cnr.id[:], int64(400), int64(objsNumber), nodes[0].pub)

		newEpochTime := (stI.TopBlock(t).Timestamp + 1000) / 1000 * 1000
		const targetEpoch = 50
		txEpoch := nmI.PrepareInvoke(t, "newEpoch", targetEpoch)
		b := stI.NewUnsignedBlock(t, txEpoch)
		b.Timestamp = newEpochTime
		stI.SignBlock(b)
		require.NoError(t, stI.Chain.AddBlock(b))
		stI.CheckHalt(t, txEpoch.Hash(), stackitem.Make(nil))

		txRep := stI.WithSigners(nodes[0].signer).PrepareInvoke(t, "putContainerReport", cnr.id[:], int64(1200), int64(objsNumber), nodes[0].pub)
		txRep.SystemFee = 1_0000_0000
		b2 := stI.NewUnsignedBlock(t, txRep)
		b2.Timestamp = newEpochTime + 50*1000 // midpoint of 100s epoch
		stI.SignBlock(b2)
		require.NoError(t, stI.Chain.AddBlock(b2))
		stI.CheckHalt(t, txRep.Hash(), stackitem.Make(nil))

		res, err := stI.TestInvoke(t, "getContainerBillingStatByNode", cnr.id[:], nodes[0].pub)
		require.NoError(t, err)
		var bs statisticsrpc.StatisticsContainerEpochBillingStat
		require.NoError(t, bs.FromStackItem(res.Pop().Item()))
		overhead := int64(objsNumber) * (16 << 10)
		require.Equal(t, int64(targetEpoch), bs.LatestEpoch.Int64())
		require.Equal(t, int64(1200)+overhead, bs.LatestContainerSize.Int64())
		require.Equal(t, int64(400*50/100+1200*50/100)+overhead, bs.LatestEpochAverageSize.Int64())
	})
}

func TestStatisticsQuotas(t *testing.T) {
	stI, cntI, balI, nmI := newStatisticsInvoker(t)
	ownerAcc := cntI.NewAccount(t)
	ownerSH := ownerAcc.ScriptHash()
	owner := user.NewFromScriptHash(ownerSH)
	cnr := newTestContainer(ownerAcc)

	balanceMint(t, balI, ownerSH, containerFee, []byte{})
	cntI.Invoke(t, cnr.id[:], "createV2", cnr.structure, cnr.invocationScript, cnr.verificationScript, cnr.sessionToken)

	t.Run("witness checks", func(t *testing.T) {
		other := cntI.NewAccount(t)
		stI.WithSigners(other).InvokeFail(t, common.ErrOwnerWitnessFailed, "setSoftContainerQuota", cnr.id[:], 100)
		stI.WithSigners(other).InvokeFail(t, common.ErrOwnerWitnessFailed, "setHardContainerQuota", cnr.id[:], 100)
		stI.WithSigners(other).InvokeFail(t, common.ErrOwnerWitnessFailed, "setSoftUserQuota", owner[:], 100)
		stI.WithSigners(other).InvokeFail(t, common.ErrOwnerWitnessFailed, "setHardUserQuota", owner[:], 100)
	})

	t.Run("alphabet management", func(t *testing.T) {
		nmI.Invoke(t, stackitem.Null{}, "setConfig", []byte{}, containerconst.AlphabetManagesQuotasKey, true)
		stI.WithSigners(ownerAcc).InvokeFail(t, common.ErrAlphabetWitnessFailed, "setSoftContainerQuota", cnr.id[:], 100)
		stI.WithSigners(ownerAcc).InvokeFail(t, common.ErrAlphabetWitnessFailed, "setHardContainerQuota", cnr.id[:], 100)
		stI.WithSigners(ownerAcc).InvokeFail(t, common.ErrAlphabetWitnessFailed, "setSoftUserQuota", owner[:], 100)
		stI.WithSigners(ownerAcc).InvokeFail(t, common.ErrAlphabetWitnessFailed, "setHardUserQuota", owner[:], 100)

		stI.Invoke(t, stackitem.Null{}, "setSoftContainerQuota", cnr.id[:], 50)
		nmI.Invoke(t, stackitem.Null{}, "setConfig", []byte{}, containerconst.AlphabetManagesQuotasKey, false)
	})

	t.Run("invalid arguments", func(t *testing.T) {
		stI.WithSigners(ownerAcc).InvokeFail(t, "invalid container id", "setSoftContainerQuota", []byte{1}, 10)
		stI.WithSigners(ownerAcc).InvokeFail(t, "invalid container id", "setHardContainerQuota", []byte{1}, 10)
		stI.InvokeFail(t, "invalid container id", "containerQuota", []byte{1})
		stI.WithSigners(ownerAcc).InvokeFail(t, "invalid user id", "setSoftUserQuota", []byte{1}, 10)
		stI.WithSigners(ownerAcc).InvokeFail(t, "invalid user id", "setHardUserQuota", []byte{1}, 10)
		stI.InvokeFail(t, "invalid user id", "userQuota", []byte{1})
	})

	t.Run("happy path and container removal cleanup", func(t *testing.T) {
		txH := stI.WithSigners(ownerAcc).Invoke(t, stackitem.Null{}, "setSoftContainerQuota", cnr.id[:], 500)
		res := stI.GetTxExecResult(t, txH)
		require.Len(t, res.Events, 1)
		require.Equal(t, stI.Hash, res.Events[0].ScriptHash)
		assertNotificationEvent(t, res.Events[0], "ContainerQuotaSet", cnr.id[:], big.NewInt(500), false)

		txH = stI.WithSigners(ownerAcc).Invoke(t, stackitem.Null{}, "setHardContainerQuota", cnr.id[:], 1000)
		res = stI.GetTxExecResult(t, txH)
		assertNotificationEvent(t, res.Events[0], "ContainerQuotaSet", cnr.id[:], big.NewInt(1000), true)

		exp := stackitem.NewStruct([]stackitem.Item{stackitem.Make(500), stackitem.Make(1000)})
		stI.Invoke(t, exp, "containerQuota", cnr.id[:])

		txH = stI.WithSigners(ownerAcc).Invoke(t, stackitem.Null{}, "setSoftUserQuota", owner[:], 2000)
		res = stI.GetTxExecResult(t, txH)
		require.Equal(t, stI.Hash, res.Events[0].ScriptHash)
		assertNotificationEvent(t, res.Events[0], "UserQuotaSet", owner[:], big.NewInt(2000), false)

		txH = stI.WithSigners(ownerAcc).Invoke(t, stackitem.Null{}, "setHardUserQuota", owner[:], 4000)
		res = stI.GetTxExecResult(t, txH)
		assertNotificationEvent(t, res.Events[0], "UserQuotaSet", owner[:], big.NewInt(4000), true)

		expUser := stackitem.NewStruct([]stackitem.Item{stackitem.Make(2000), stackitem.Make(4000)})
		stI.Invoke(t, expUser, "userQuota", owner[:])

		// Removing container deletes its container quota key (prefix 0x04) in statistics.
		quotaKey := append([]byte{4}, cnr.id[:]...)
		require.NotNil(t, getContractStorageItem(t, stI.Executor, stI.Hash, quotaKey))
		cntI.Invoke(t, stackitem.Null{}, "remove", cnr.id[:], nil, nil, nil)
		require.Nil(t, getContractStorageItem(t, stI.Executor, stI.Hash, quotaKey))
		stI.InvokeFail(t, containerconst.ErrorDeleted, "containerQuota", cnr.id[:])
	})
}

func TestStatisticsAuth(t *testing.T) {
	stI, cntI, _, _ := newStatisticsInvoker(t)
	other := cntI.NewAccount(t)
	otherSt := stI.WithSigners(other)

	ownerAddr := user.NewFromScriptHash(other.ScriptHash())
	someCID := randomBytes(32)

	otherSt.InvokeFail(t, common.ErrAlphabetWitnessFailed, "removeContainer", someCID, ownerAddr[:])
	otherSt.InvokeFail(t, common.ErrAlphabetWitnessFailed, "removeContainerNodeReports", someCID, ownerAddr[:], []any{})
	otherSt.InvokeFail(t, common.ErrAlphabetWitnessFailed, "migrate", 10)
	stI.InvokeFail(t, "non-positive limit", "migrate", 0)
	stI.InvokeFail(t, "non-positive limit", "migrate", -1)
	otherSt.Invoke(t, 2, "migrationState")

	stI.InvokeFail(t, "only container contract can transfer container statistics",
		"transferContainer", someCID, ownerAddr[:], ownerAddr[:])
	otherSt.InvokeFail(t, "only container contract can transfer container statistics",
		"transferContainer", someCID, ownerAddr[:], ownerAddr[:])
}

func TestStatisticsTransfer(t *testing.T) {
	stI, cntI, balI, _ := newStatisticsInvoker(t)

	usr1 := cntI.NewAccount(t)
	usr2 := cntI.NewAccount(t)
	usr1Addr := user.NewFromScriptHash(usr1.ScriptHash())
	usr2Addr := user.NewFromScriptHash(usr2.ScriptHash())

	node := newStorageNode(t, cntI)
	cnr := newTestContainer(usr1)
	balanceMint(t, balI, usr1.ScriptHash(), containerFee, []byte{})
	cntI.Invoke(t, cnr.id[:], "createV2", cnr.structure, cnr.invocationScript, cnr.verificationScript, cnr.sessionToken)
	cntI.Invoke(t, stackitem.Null{}, "addNextEpochNodes", cnr.id[:], 0, []any{node.pub})
	cntI.Invoke(t, stackitem.Null{}, "commitContainerListUpdate", cnr.id[:], []uint8{1})

	const reportedSize = 98765
	stI.WithSigners(node.signer).Invoke(t, stackitem.Null{}, "putContainerReport", cnr.id[:], reportedSize, 12, node.pub)
	stI.Invoke(t, stackitem.Make(reportedSize), "getTakenSpaceByUser", usr1Addr[:])
	stI.Invoke(t, stackitem.Make(0), "getTakenSpaceByUser", usr2Addr[:])

	cntI.NewInvoker(cntI.Hash, usr1, usr2).Invoke(t, true, "transfer", usr2.ScriptHash(), cnr.id[:], nil)

	stI.Invoke(t, stackitem.Make(0), "getTakenSpaceByUser", usr1Addr[:])
	stI.Invoke(t, stackitem.Make(reportedSize), "getTakenSpaceByUser", usr2Addr[:])
	cntI.Invoke(t, stackitem.Make(0), "getTakenSpaceByUser", usr1Addr[:])
	cntI.Invoke(t, stackitem.Make(reportedSize), "getTakenSpaceByUser", usr2Addr[:])
}

func TestStatisticsDeprecatedContainerProxy(t *testing.T) {
	var (
		stI, cntI, balI, _ = newStatisticsInvoker(t)

		owner     = cntI.NewAccount(t)
		ownerAddr = user.NewFromScriptHash(owner.ScriptHash())
		node      = newStorageNode(t, cntI)
		cnr       = newTestContainer(owner)

		nodeCntInvoker  = cntI.WithSigners(node.signer)
		ownerCntInvoker = cntI.WithSigners(owner)
	)

	balanceMint(t, balI, owner.ScriptHash(), containerFee, []byte{})
	cntI.Invoke(t, cnr.id[:], "createV2", cnr.structure, cnr.invocationScript, cnr.verificationScript, cnr.sessionToken)
	cntI.Invoke(t, stackitem.Null{}, "addNextEpochNodes", cnr.id[:], 0, []any{node.pub})
	cntI.Invoke(t, stackitem.Null{}, "commitContainerListUpdate", cnr.id[:], []uint8{1})

	// Deprecated container write methods work with CalledByEntry witness scope and persist in statistics.
	invokeCalledByEntry(t, nodeCntInvoker, "putReport", cnr.id[:], int64(2048), int64(16), node.pub)
	invokeCalledByEntry(t, ownerCntInvoker, "setSoftContainerQuota", cnr.id[:], int64(5000))
	invokeCalledByEntry(t, ownerCntInvoker, "setHardContainerQuota", cnr.id[:], int64(10000))
	invokeCalledByEntry(t, ownerCntInvoker, "setSoftUserQuota", ownerAddr[:], int64(20000))
	invokeCalledByEntry(t, ownerCntInvoker, "setHardUserQuota", ownerAddr[:], int64(40000))

	// Verify statistics holds the written state.
	stI.Invoke(t, stackitem.Make(2048), "getTakenSpaceByUser", ownerAddr[:])
	stI.Invoke(t, stackitem.NewStruct([]stackitem.Item{stackitem.Make(5000), stackitem.Make(10000)}), "containerQuota", cnr.id[:])
	stI.Invoke(t, stackitem.NewStruct([]stackitem.Item{stackitem.Make(20000), stackitem.Make(40000)}), "userQuota", ownerAddr[:])

	// Write directly to statistics and verify deprecated container getters reflect it.
	stI.WithSigners(node.signer).Invoke(t, stackitem.Null{}, "putContainerReport", cnr.id[:], int64(4096), int64(32), node.pub)

	cntI.Invoke(t, stackitem.Make(4096), "getTakenSpaceByUser", ownerAddr[:])
	res, err := cntI.TestInvoke(t, "getNodeReportSummary", cnr.id[:])
	require.NoError(t, err)
	var summ statisticsrpc.StatisticsContainerNodeReportSummary
	require.NoError(t, summ.FromStackItem(res.Pop().Item()))
	require.Equal(t, int64(4096), summ.ContainerSize.Int64())
	require.Equal(t, int64(32), summ.NumberOfObjects.Int64())

	res, err = cntI.TestInvoke(t, "getReportByNode", cnr.id[:], node.pub)
	require.NoError(t, err)
	var rep statisticsrpc.StatisticsContainerNodeReport
	require.NoError(t, rep.FromStackItem(res.Pop().Item()))
	require.Equal(t, int64(4096), rep.ContainerSize.Int64())

	res, err = cntI.TestInvoke(t, "getReportByAccount", cnr.id[:], node.signer.ScriptHash())
	require.NoError(t, err)
	require.NoError(t, rep.FromStackItem(res.Pop().Item()))
	require.Equal(t, int64(4096), rep.ContainerSize.Int64())

	res, err = cntI.TestInvoke(t, "iterateReports", cnr.id[:])
	require.NoError(t, err)
	require.Len(t, parseStatisticsNodeReports(t, res), 1)

	res, err = cntI.TestInvoke(t, "getBillingStatByNode", cnr.id[:], node.pub)
	require.NoError(t, err)
	var bs statisticsrpc.StatisticsContainerEpochBillingStat
	require.NoError(t, bs.FromStackItem(res.Pop().Item()))
	require.Equal(t, int64(4096+32*(16<<10)), bs.LatestContainerSize.Int64())

	res, err = cntI.TestInvoke(t, "iterateBillingStats", cnr.id[:])
	require.NoError(t, err)
	require.Len(t, parseStatisticsBillingStats(t, res), 1)

	res, err = cntI.TestInvoke(t, "iterateAllReportSummaries")
	require.NoError(t, err)
	require.Len(t, iteratorToArray(res.Pop().Value().(*storage.Iterator)), 1)

	cntI.Invoke(t, stackitem.NewStruct([]stackitem.Item{stackitem.Make(5000), stackitem.Make(10000)}), "containerQuota", cnr.id[:])
	cntI.Invoke(t, stackitem.NewStruct([]stackitem.Item{stackitem.Make(20000), stackitem.Make(40000)}), "userQuota", ownerAddr[:])
}

func TestStatisticsBatchedMigrationAndBalance(t *testing.T) {
	e := newExecutor(t)

	nnsHash := deployDefaultNNS(t, e)
	netmapHash := deployNetmapContract(t, e,
		containerconst.RegistrationFeeKey, int64(containerFee),
		containerconst.AliasFeeKey, int64(containerAliasFee),
		containerconst.EpochDurationKey, int64(epochDuration),
		balanceconst.BasicIncomeRateKey, int64(basicIncomeRate),
	)
	balanceHash := deployBalanceContract(t, e)
	deployProxyContract(t, e)
	containerHash := deployContainerContract(t, e, &netmapHash, &balanceHash, &nnsHash)

	cntI := e.CommitteeInvoker(containerHash)
	balI := e.CommitteeInvoker(balanceHash)
	nmI := e.CommitteeInvoker(netmapHash)

	nodes := []testNodeInfo{
		newStorageNode(t, cntI),
		newStorageNode(t, cntI),
	}
	for i, n := range nodes {
		nodeInvoker := nmI.WithSigners(append(nmI.Signers, n.acc)...)
		nodeInvoker.Invoke(t, stackitem.Null{}, "addNode", stackitem.NewStruct([]stackitem.Item{
			stackitem.NewArray([]stackitem.Item{stackitem.Make(fmt.Sprintf("grpcs://192.0.2.%d:8090", i))}),
			stackitem.NewMapWithValue([]stackitem.MapElement{
				{Key: stackitem.Make("Capacity"), Value: stackitem.Make("100500")},
			}),
			stackitem.NewByteArray(n.pub),
			stackitem.Make(n.state),
		}))
	}
	nmI.Invoke(t, stackitem.Null{}, "setCleanupThreshold", 0)
	var currEpoch int64 = 10
	nmI.Invoke(t, stackitem.Null{}, "newEpoch", currEpoch)

	nodesKeys := []any{nodes[0].pub, nodes[1].pub}

	owner1 := cntI.NewAccount(t)
	owner2 := cntI.NewAccount(t)
	owner1Addr := user.NewFromScriptHash(owner1.ScriptHash())
	owner2Addr := user.NewFromScriptHash(owner2.ScriptHash())

	type cnrFixture struct {
		cnr       testContainer
		owner     neotest.Signer
		sizeNode0 int64
		sizeNode1 int64
		objsNode0 int64
		objsNode1 int64
		softQuota int64
		hardQuota int64
	}
	fixtures := []cnrFixture{
		{cnr: newTestContainer(owner1), owner: owner1, sizeNode0: 1 << 30, sizeNode1: 2 << 30, objsNode0: 10, objsNode1: 20, softQuota: 1000, hardQuota: 2000},
		{cnr: newTestContainer(owner1), owner: owner1, sizeNode0: 3 << 30, sizeNode1: 1 << 30, objsNode0: 30, objsNode1: 40, softQuota: 3000, hardQuota: 4000},
		{cnr: newTestContainer(owner2), owner: owner2, sizeNode0: 2 << 30, sizeNode1: 2 << 30, objsNode0: 50, objsNode1: 60, softQuota: 5000, hardQuota: 6000},
	}

	for _, f := range fixtures {
		balanceMint(t, balI, f.owner.ScriptHash(), containerFee+100*basicIncomeRate, []byte{})
		cntI.Invoke(t, f.cnr.id[:], "createV2", f.cnr.structure, f.cnr.invocationScript, f.cnr.verificationScript, f.cnr.sessionToken)
		cntI.Invoke(t, stackitem.Null{}, "addNextEpochNodes", f.cnr.id[:], 0, nodesKeys)
		cntI.Invoke(t, stackitem.Null{}, "commitContainerListUpdate", f.cnr.id[:], []uint8{uint8(len(nodesKeys))})

		cntI.WithSigners(nodes[0].signer).Invoke(t, stackitem.Null{}, "putReport", f.cnr.id[:], f.sizeNode0, f.objsNode0, nodes[0].pub)
		cntI.WithSigners(nodes[1].signer).Invoke(t, stackitem.Null{}, "putReport", f.cnr.id[:], f.sizeNode1, f.objsNode1, nodes[1].pub)

		cntI.WithSigners(f.owner).Invoke(t, stackitem.Null{}, "setSoftContainerQuota", f.cnr.id[:], f.softQuota)
		cntI.WithSigners(f.owner).Invoke(t, stackitem.Null{}, "setHardContainerQuota", f.cnr.id[:], f.hardQuota)
	}
	cntI.WithSigners(owner1).Invoke(t, stackitem.Null{}, "setSoftUserQuota", owner1Addr[:], 11111)
	cntI.WithSigners(owner1).Invoke(t, stackitem.Null{}, "setHardUserQuota", owner1Addr[:], 22222)
	cntI.WithSigners(owner2).Invoke(t, stackitem.Null{}, "setSoftUserQuota", owner2Addr[:], 33333)
	cntI.WithSigners(owner2).Invoke(t, stackitem.Null{}, "setHardUserQuota", owner2Addr[:], 44444)

	// Advance epochs so reports are billable for currEpoch-1.
	currEpoch++
	nmI.Invoke(t, stackitem.Null{}, "newEpoch", currEpoch)
	currEpoch++
	nmI.Invoke(t, stackitem.Null{}, "newEpoch", currEpoch)

	// Deploy statistics against pre-populated container.
	statisticsHash := deployStatisticsContract(t, e)
	stI := e.CommitteeInvoker(statisticsHash)

	// State must be 0 (NotStarted).
	stI.Invoke(t, 0, "migrationState")

	// Direct calls on unmigrated statistics must fail.
	stI.InvokeFail(t, "statistics migration is not complete", "getTakenSpaceByUser", owner1Addr[:])
	stI.InvokeFail(t, "statistics migration is not complete", "iterateAllContainerReportSummaries")
	stI.InvokeFail(t, "statistics migration is not complete", "containerQuota", fixtures[0].cnr.id[:])
	stI.InvokeFail(t, "statistics migration is not complete", "userQuota", owner1Addr[:])
	stI.WithSigners(nodes[0].signer).InvokeFail(t, "statistics migration is not complete",
		"putContainerReport", fixtures[0].cnr.id[:], int64(1), int64(1), nodes[0].pub)

	// Before migration starts, balance falls back to container and settles payment.
	balBefore := balance(t, balI, owner1)
	balI.Invoke(t, true, "settleContainerPayment", fixtures[0].cnr.id[:])
	require.Less(t, balance(t, balI, owner1), balBefore)
	require.Nil(t, getContractStorageItem(t, e, balanceHash, []byte{'f'}))

	// Start batched migration with a small limit so multiple batches are needed.
	stI.Invoke(t, 1, "migrate", 2)
	stI.Invoke(t, 1, "migrationState")

	// While migration is in progress: container reads work locally, writes are blocked, balance still falls back.
	cntI.Invoke(t, stackitem.Make(fixtures[0].sizeNode0+fixtures[0].sizeNode1+fixtures[1].sizeNode0+fixtures[1].sizeNode1),
		"getTakenSpaceByUser", owner1Addr[:])
	cntI.WithSigners(nodes[0].signer).InvokeFail(t, "migration to statistics contract is in progress",
		"putReport", fixtures[0].cnr.id[:], int64(1), int64(1), nodes[0].pub)
	cntI.WithSigners(owner1).InvokeFail(t, "migration to statistics contract is in progress",
		"setSoftContainerQuota", fixtures[0].cnr.id[:], int64(1))
	cntI.WithSigners(owner1).InvokeFail(t, "migration to statistics contract is in progress",
		"setSoftUserQuota", owner1Addr[:], int64(1))
	cntI.InvokeFail(t, "migration to statistics contract is in progress",
		"remove", fixtures[0].cnr.id[:], nil, nil, nil)
	cntI.InvokeFail(t, "migration to statistics contract is in progress",
		"commitContainerListUpdate", fixtures[0].cnr.id[:], []uint8{1})
	cntI.NewInvoker(cntI.Hash, owner1, owner2).InvokeFail(t, "migration to statistics contract is in progress",
		"transfer", owner2.ScriptHash(), fixtures[0].cnr.id[:], nil)

	balBefore = balance(t, balI, owner1)
	balI.Invoke(t, true, "settleContainerPayment", fixtures[1].cnr.id[:])
	require.Less(t, balance(t, balI, owner1), balBefore)

	// Drive remaining batches to completion.
	batches := 1
	for {
		var done bool
		stI.InvokeAndCheck(t, func(t testing.TB, stack []stackitem.Item) {
			require.Len(t, stack, 1)
			st, err := stack[0].TryInteger()
			require.NoError(t, err)
			if st.Int64() == 2 {
				done = true
			} else {
				require.EqualValues(t, 1, st.Int64())
			}
		}, "migrate", 2)
		batches++
		if done {
			break
		}
	}
	require.Greater(t, batches, 2)
	stI.Invoke(t, 2, "migrationState")
	stI.Invoke(t, 2, "migrate", 10) // idempotent

	// Verify exact data parity on statistics.
	res, err := stI.TestInvoke(t, "iterateAllContainerReportSummaries")
	require.NoError(t, err)
	sumItems := iteratorToArray(res.Pop().Value().(*storage.Iterator))
	require.Len(t, sumItems, len(fixtures))

	expSummaries := make(map[cid.ID]struct{ size, objs int64 }, len(fixtures))
	for _, f := range fixtures {
		expSummaries[f.cnr.id] = struct{ size, objs int64 }{
			size: f.sizeNode0 + f.sizeNode1,
			objs: f.objsNode0 + f.objsNode1,
		}
		stI.Invoke(t, stackitem.NewStruct([]stackitem.Item{
			stackitem.Make(f.softQuota),
			stackitem.Make(f.hardQuota),
		}), "containerQuota", f.cnr.id[:])

		repStack, err := stI.TestInvoke(t, "iterateContainerReports", f.cnr.id[:])
		require.NoError(t, err)
		require.Len(t, parseStatisticsNodeReports(t, repStack), 2)

		billStack, err := stI.TestInvoke(t, "iterateContainerBillingStats", f.cnr.id[:])
		require.NoError(t, err)
		require.Len(t, parseStatisticsBillingStats(t, billStack), 2)
	}
	for _, item := range sumItems {
		kv := item.Value().([]stackitem.Item)
		rawCID, err := kv[0].TryBytes()
		require.NoError(t, err)
		var summ statisticsrpc.StatisticsContainerNodeReportSummary
		require.NoError(t, summ.FromStackItem(kv[1]))
		exp := expSummaries[cid.ID(rawCID)]
		require.Equal(t, exp.size, summ.ContainerSize.Int64())
		require.Equal(t, exp.objs, summ.NumberOfObjects.Int64())
	}

	stI.Invoke(t, stackitem.Make(fixtures[0].sizeNode0+fixtures[0].sizeNode1+fixtures[1].sizeNode0+fixtures[1].sizeNode1),
		"getTakenSpaceByUser", owner1Addr[:])
	stI.Invoke(t, stackitem.Make(fixtures[2].sizeNode0+fixtures[2].sizeNode1),
		"getTakenSpaceByUser", owner2Addr[:])
	stI.Invoke(t, stackitem.NewStruct([]stackitem.Item{stackitem.Make(11111), stackitem.Make(22222)}),
		"userQuota", owner1Addr[:])
	stI.Invoke(t, stackitem.NewStruct([]stackitem.Item{stackitem.Make(33333), stackitem.Make(44444)}),
		"userQuota", owner2Addr[:])

	// Verify balance switches to statistics (and caches its hash at 'f'):
	// create a brand-new container and report ONLY to statistics, never to container.
	postCnr := newTestContainer(owner2)
	balanceMint(t, balI, owner2.ScriptHash(), containerFee+100*basicIncomeRate, []byte{})
	cntI.Invoke(t, postCnr.id[:], "createV2", postCnr.structure, postCnr.invocationScript, postCnr.verificationScript, postCnr.sessionToken)
	cntI.Invoke(t, stackitem.Null{}, "addNextEpochNodes", postCnr.id[:], 0, nodesKeys)
	cntI.Invoke(t, stackitem.Null{}, "commitContainerListUpdate", postCnr.id[:], []uint8{uint8(len(nodesKeys))})

	stI.WithSigners(nodes[0].signer).Invoke(t, stackitem.Null{}, "putContainerReport", postCnr.id[:], int64(2<<30), int64(0), nodes[0].pub)
	require.Nil(t, getContractStorageItem(t, e, containerHash, append([]byte{'s'}, postCnr.id[:]...)))

	currEpoch++
	nmI.Invoke(t, stackitem.Null{}, "newEpoch", currEpoch)
	currEpoch++
	nmI.Invoke(t, stackitem.Null{}, "newEpoch", currEpoch)

	owner2BalBefore := balance(t, balI, owner2)
	node0BalBefore := balance(t, balI, nodes[0].signer)
	balI.Invoke(t, true, "settleContainerPayment", postCnr.id[:])
	require.Equal(t, owner2BalBefore-2*basicIncomeRate, balance(t, balI, owner2))
	require.Equal(t, node0BalBefore+2*basicIncomeRate, balance(t, balI, nodes[0].signer))
	require.Equal(t, statisticsHash.BytesBE(), getContractStorageItem(t, e, balanceHash, []byte{'f'}))
}
