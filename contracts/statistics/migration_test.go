package statistics_test

import (
	"testing"

	"github.com/nspcc-dev/neo-go/pkg/core/interop/storage"
	"github.com/nspcc-dev/neo-go/pkg/encoding/fixedn"
	"github.com/nspcc-dev/neo-go/pkg/vm/stackitem"
	"github.com/nspcc-dev/neofs-contract/rpc/statistics"
	"github.com/nspcc-dev/neofs-contract/tests/dump"
	"github.com/nspcc-dev/neofs-contract/tests/migration"
	"github.com/stretchr/testify/require"
)

func TestMigrationFromContainerDump(t *testing.T) {
	err := dump.IterateDumps("../../testdata", func(id dump.ID, r *dump.Reader) {
		t.Run(id.String()+"/statistics", func(t *testing.T) {
			testMigrationFromDump(t, r)
		})
	})
	require.NoError(t, err)
}

func testMigrationFromDump(t *testing.T, d *dump.Reader) {
	const (
		batchSize    = 30
		maxGasBudget = 20_0000_0000 // 20 GAS default MaxGasInvoke
	)

	c := migration.NewContract(t, d, "container", migration.ContractOptions{
		SourceCodeDir: "../container",
	})
	c.CheckUpdateSuccess(t)

	type expectedContainer struct {
		cid     []byte
		owner   []byte
		summary statistics.StatisticsContainerNodeReportSummary
		reports []statistics.StatisticsContainerNodeReport
		billing []statistics.StatisticsContainerEpochBillingStat
	}

	var expected []expectedContainer
	expectedUserSpace := make(map[string]int64)

	sumIt, ok := c.Call(t, "iterateAllReportSummaries").Value().(*storage.Iterator)
	require.True(t, ok)
	for sumIt.Next() {
		kv := sumIt.Value().Value().([]stackitem.Item)
		cidBytes, err := kv[0].TryBytes()
		require.NoError(t, err)

		var summ statistics.StatisticsContainerNodeReportSummary
		require.NoError(t, summ.FromStackItem(kv[1]))

		ownerBytes, err := c.Call(t, "owner", cidBytes).TryBytes()
		require.NoError(t, err)
		expectedUserSpace[string(ownerBytes)] += summ.ContainerSize.Int64()

		var reps []statistics.StatisticsContainerNodeReport
		repIt, ok := c.Call(t, "iterateReports", cidBytes).Value().(*storage.Iterator)
		require.True(t, ok)
		for repIt.Next() {
			var rep statistics.StatisticsContainerNodeReport
			require.NoError(t, rep.FromStackItem(repIt.Value()))
			reps = append(reps, rep)
		}

		var stats []statistics.StatisticsContainerEpochBillingStat
		billIt, ok := c.Call(t, "iterateBillingStats", cidBytes).Value().(*storage.Iterator)
		require.True(t, ok)
		for billIt.Next() {
			var st statistics.StatisticsContainerEpochBillingStat
			require.NoError(t, st.FromStackItem(billIt.Value()))
			stats = append(stats, st)
		}

		expected = append(expected, expectedContainer{
			cid:     cidBytes,
			owner:   ownerBytes,
			summary: summ,
			reports: reps,
			billing: stats,
		})
	}
	require.NotEmpty(t, expected)

	statsInv, deployGas := c.DeployContract(t, ".")
	t.Logf("deploy GAS: %s", fixedn.Fixed8(deployGas))
	require.Less(t, deployGas, int64(maxGasBudget), "deploy tx GAS exceeded budget")

	c.RegisterContractInNNS(t, "statistics", statsInv.Hash)

	stateStack, err := statsInv.TestInvoke(t, "migrationState")
	require.NoError(t, err)
	require.EqualValues(t, 0, stateStack.Pop().BigInt().Int64())

	var (
		batches     int
		maxBatchGas int64
		totalGas    int64
	)
	for {
		var done bool
		txHash := statsInv.InvokeAndCheck(t, func(t testing.TB, stack []stackitem.Item) {
			require.Len(t, stack, 1)
			st, err := stack[0].TryInteger()
			require.NoError(t, err)
			if st.Int64() == 2 {
				done = true
			} else {
				require.EqualValues(t, 1, st.Int64())
			}
		}, "migrate", batchSize)
		res := statsInv.GetTxExecResult(t, txHash)
		batches++
		totalGas += res.GasConsumed
		if res.GasConsumed > maxBatchGas {
			maxBatchGas = res.GasConsumed
		}
		require.Less(t, res.GasConsumed, int64(maxGasBudget),
			"batch %d GAS (%s) exceeded budget", batches, fixedn.Fixed8(res.GasConsumed))
		if done {
			break
		}
	}
	t.Logf("migrated %d containers in %d batches; max batch GAS: %s, total migration GAS: %s",
		len(expected), batches, fixedn.Fixed8(maxBatchGas), fixedn.Fixed8(totalGas))
	require.Greater(t, batches, 1)

	stateStack, err = statsInv.TestInvoke(t, "migrationState")
	require.NoError(t, err)
	require.EqualValues(t, 2, stateStack.Pop().BigInt().Int64())

	// Verify migrated summaries, reports, billing stats, and recomputed user space.
	migratedSummaries := make(map[string]statistics.StatisticsContainerNodeReportSummary, len(expected))
	stSumStack, err := statsInv.TestInvoke(t, "iterateAllContainerReportSummaries")
	require.NoError(t, err)
	stSumIt := stSumStack.Pop().Value().(*storage.Iterator)
	for stSumIt.Next() {
		kv := stSumIt.Value().Value().([]stackitem.Item)
		cidBytes, err := kv[0].TryBytes()
		require.NoError(t, err)
		var summ statistics.StatisticsContainerNodeReportSummary
		require.NoError(t, summ.FromStackItem(kv[1]))
		migratedSummaries[string(cidBytes)] = summ
	}
	require.Len(t, migratedSummaries, len(expected))

	for _, exp := range expected {
		gotSumm, ok := migratedSummaries[string(exp.cid)]
		require.True(t, ok)
		require.Equal(t, exp.summary, gotSumm)

		stRepStack, err := statsInv.TestInvoke(t, "iterateContainerReports", exp.cid)
		require.NoError(t, err)
		var gotReps []statistics.StatisticsContainerNodeReport
		repIt := stRepStack.Pop().Value().(*storage.Iterator)
		for repIt.Next() {
			var rep statistics.StatisticsContainerNodeReport
			require.NoError(t, rep.FromStackItem(repIt.Value()))
			gotReps = append(gotReps, rep)
		}
		require.Equal(t, exp.reports, gotReps)

		stBillStack, err := statsInv.TestInvoke(t, "iterateContainerBillingStats", exp.cid)
		require.NoError(t, err)
		var gotStats []statistics.StatisticsContainerEpochBillingStat
		billIt := stBillStack.Pop().Value().(*storage.Iterator)
		for billIt.Next() {
			var st statistics.StatisticsContainerEpochBillingStat
			require.NoError(t, st.FromStackItem(billIt.Value()))
			gotStats = append(gotStats, st)
		}
		require.Equal(t, exp.billing, gotStats)
	}

	for ownerStr, expSpace := range expectedUserSpace {
		ownerBytes := []byte(ownerStr)
		spaceStack, err := statsInv.TestInvoke(t, "getTakenSpaceByUser", ownerBytes)
		require.NoError(t, err)
		require.Equal(t, expSpace, spaceStack.Pop().BigInt().Int64())

		// Verify deprecated container getter transparently proxies to statistics.
		cnrSpace, err := c.Call(t, "getTakenSpaceByUser", ownerBytes).TryInteger()
		require.NoError(t, err)
		require.Equal(t, expSpace, cnrSpace.Int64())
	}
}
