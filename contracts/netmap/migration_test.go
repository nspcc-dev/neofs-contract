package netmap_test

import (
	"bytes"
	"math/big"
	"slices"
	"testing"

	"github.com/nspcc-dev/neo-go/pkg/core/interop/storage"
	"github.com/nspcc-dev/neo-go/pkg/crypto/keys"
	"github.com/nspcc-dev/neo-go/pkg/io"
	"github.com/nspcc-dev/neo-go/pkg/vm/stackitem"
	"github.com/nspcc-dev/neofs-contract/tests/dump"
	"github.com/nspcc-dev/neofs-contract/tests/migration"
	"github.com/stretchr/testify/require"
)

const name = "netmap"

func TestMigration(t *testing.T) {
	err := dump.IterateDumps("../../testdata", func(id dump.ID, r *dump.Reader) {
		t.Run(id.String()+"/"+name, func(t *testing.T) {
			testMigrationFromDump(t, r)
		})
	})
	require.NoError(t, err)
}

func testMigrationFromDump(t *testing.T, d *dump.Reader) {
	// init test contract shell
	c := migration.NewContract(t, d, "netmap", migration.ContractOptions{})

	// gather values which can't be fetched via contract API
	vSnapshotCount := c.GetStorageItem([]byte("snapshotCount"))
	require.NotNil(t, vSnapshotCount)

	// read previous values using contract API
	readUint64 := func(method string, args ...any) uint64 {
		n, err := c.Call(t, method, args...).TryInteger()
		require.NoError(t, err)
		return n.Uint64()
	}

	readNodes := func(epoch uint64) []stackitem.Item {
		var (
			nodes []stackitem.Item
			args  []any
		)
		if epoch != 0 {
			args = append(args, epoch)
		}

		iter := c.Call(t, "listNodes", args...).Value().(*storage.Iterator)
		for iter.Next() {
			nodes = append(nodes, iter.Value())
		}
		return nodes
	}
	readCandidates := func() []stackitem.Item {
		var nodes []stackitem.Item

		iter := c.Call(t, "listCandidates").Value().(*storage.Iterator)
		for iter.Next() {
			nodes = append(nodes, iter.Value())
		}
		return nodes
	}
	readVersion := func() uint64 { return readUint64("version") }
	readCurrentEpoch := func() uint64 { return readUint64("epoch") }
	readCurrentEpochBlock := func() uint64 { return readUint64("lastEpochBlock") }
	readConfigs := func() []stackitem.Item {
		return c.Call(t, "listConfig").Value().([]stackitem.Item)
	}

	prevCurrentEpoch := readCurrentEpoch()
	prevCurrentEpochBlock := readCurrentEpochBlock()
	prevNodes := readNodes(prevCurrentEpoch)
	prevNodesPrevEpoch := readNodes(prevCurrentEpoch - 1)
	prevCandidates := readCandidates()
	prevConfigs := readConfigs()

	// pre-set Inner Ring
	ir := make(keys.PublicKeys, 2)
	for i := range ir {
		k, err := keys.NewPrivateKey()
		require.NoError(t, err)
		ir[i] = k.PublicKey()
	}

	c.SetInnerRing(t, ir)

	readNetmapVersion := func() int64 {
		v, err := c.Call(t, "networkMapVersion").TryInteger()
		require.NoError(t, err)
		return v.Int64()
	}

	c.CheckUpdateSuccess(t)

	// check that contract was updates as expected
	newVersion := readVersion()
	newCurrentEpoch := readCurrentEpoch()
	newCurrentEpochBlock := readCurrentEpochBlock()
	newNodes := readNodes(prevCurrentEpoch)
	newNodesPrevEpoch := readNodes(prevCurrentEpoch - 1)
	newCandidates := readCandidates()
	newConfigs := readConfigs()
	newNetmapVersion := readNetmapVersion()

	require.Equal(t, uint64(29*1000), newVersion)
	require.Nil(t, c.GetStorageItem([]byte("innerring")), "Inner Ring nodes should be removed")
	require.Equal(t, prevCurrentEpoch, newCurrentEpoch, "current epoch should remain")
	require.Equal(t, prevCurrentEpochBlock, newCurrentEpochBlock, "current epoch block should remain (method)")
	require.Nil(t, c.GetStorageItem([]byte("snapshotBlock")), "current epoch block should be removed (storage)")
	require.EqualValues(t, prevCurrentEpochBlock, readUint64("getEpochBlock", prevCurrentEpoch),
		"current epoch block should be resolvable")
	require.EqualValues(t, 2, newNetmapVersion, "netmap version should be set and should be 2")
	// Adjust configs for migration.
	prevConfigs = slices.DeleteFunc(prevConfigs, func(s stackitem.Item) bool {
		sa := s.Value().([]stackitem.Item)

		return len(sa) > 0 &&
			// IR fee is dropped in 0.24.0.
			(bytes.Equal(sa[0].Value().([]byte), []byte("InnerRingCandidateFee")) ||
				// NodeV2/Maintenance/Audit flags are gone with 0.26.0.
				bytes.Equal(sa[0].Value().([]byte), []byte("AuditFee")) ||
				bytes.Equal(sa[0].Value().([]byte), []byte("MaintenanceModeAllowed")) ||
				bytes.Equal(sa[0].Value().([]byte), []byte("UseNodeV2")) ||
				// Homomorphic hashing was deprecated in API 2.23 and must be
				// removed starting from 0.27.0 contracts
				bytes.Equal(sa[0].Value().([]byte), []byte("HomomorphicHashingDisabled")))
	})
	// v0.30 new TS lifetime
	prevConfigs = append(prevConfigs, stackitem.NewStruct([]stackitem.Item{
		stackitem.Make("TombstoneLifetime"),
		stackitem.Make(stackitem.NewBigInteger(new(big.Int).SetUint64(604800)).Bytes())}))
	// NeoGo 0.123.0 quirk.
	for i := range newConfigs {
		newConfigs[i] = stackitem.DeepCopy(newConfigs[i], true)
	}
	for i := range prevConfigs {
		prevConfigs[i] = stackitem.DeepCopy(prevConfigs[i], true)
	}
	require.ElementsMatch(t, prevConfigs, newConfigs, "config should remain")
	require.Equal(t, prevNodes, newNodes)
	require.Equal(t, prevNodesPrevEpoch, newNodesPrevEpoch)
	require.Equal(t, prevCandidates, newCandidates)
	require.ElementsMatch(t, ir, c.InnerRing(t))

	var cleanupThreshItem = c.GetStorageItem([]byte("t"))
	cleanupThresh := io.NewBinReaderFromBuf(cleanupThreshItem).ReadVarUint()
	require.EqualValues(t, 3, cleanupThresh)

	require.Nil(t, c.GetStorageItem([]byte("snapshotCurrent")))
	c.SeekStorage([]byte("candidate"), func(_, _ []byte) bool {
		t.Fail()
		return false
	})
	c.SeekStorage([]byte("snapshot_"), func(_, _ []byte) bool {
		t.Fail()
		return false
	})
}
