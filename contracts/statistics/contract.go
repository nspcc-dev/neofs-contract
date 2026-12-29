package statistics

import (
	"github.com/nspcc-dev/neo-go/pkg/interop"
	"github.com/nspcc-dev/neo-go/pkg/interop/contract"
	"github.com/nspcc-dev/neo-go/pkg/interop/convert"
	"github.com/nspcc-dev/neo-go/pkg/interop/iterator"
	"github.com/nspcc-dev/neo-go/pkg/interop/native/crypto"
	"github.com/nspcc-dev/neo-go/pkg/interop/native/management"
	"github.com/nspcc-dev/neo-go/pkg/interop/native/std"
	"github.com/nspcc-dev/neo-go/pkg/interop/runtime"
	"github.com/nspcc-dev/neo-go/pkg/interop/storage"
	"github.com/nspcc-dev/neofs-contract/common"
	cst "github.com/nspcc-dev/neofs-contract/contracts/container/containerconst"
)

type (
	// ContainerEpochBillingStat represents container billing statistics for a
	// certain epoch. Sizes include the billing size of every object.
	ContainerEpochBillingStat struct {
		Account interop.Hash160

		LatestContainerSize    uint64
		LatestEpoch            uint64
		LastUpdateTime         uint64
		LatestEpochAverageSize uint64

		PreviousContainerSize    uint64
		PreviousEpoch            uint64
		PreviousEpochAverageSize uint64
	}

	// ContainerNodeReport is a report by a certain storage node about its
	// storage engine's volume it uses for a certain container.
	ContainerNodeReport struct {
		PublicKey       interop.PublicKey
		ContainerSize   uint64
		NumberOfObjects uint64
		NumberOfReports uint64
		LastUpdateEpoch uint64
	}

	// ContainerNodeReportSummary is the summary of all [ContainerNodeReport]
	// claimed by all storage nodes.
	ContainerNodeReportSummary struct {
		ContainerSize   uint64
		NumberOfObjects uint64
	}

	// Quota describes size limitation for a container or for a user as a sum of
	// all objects in all containers owned by the user.
	Quota struct {
		SoftLimit uint64
		HardLimit uint64
	}

	summaryKV struct {
		CID     interop.Hash256
		Summary ContainerNodeReportSummary
	}

	containerQuotaKV struct {
		CID   interop.Hash256
		Quota Quota
	}
)

const (
	reportsSummaryPrefix byte = iota
	reportersPrefix
	billingInfoPrefix
	userLoadPrefix
	containerQuotaPrefix
	userQuotaPrefix

	migrationStateKey  byte = 0xfd
	migrationPhaseKey  byte = 0xfe
	migrationCursorKey byte = 0xff
)

const (
	netmapContractKey    byte = 0x80
	containerContractKey byte = 0x81
)

const (
	maxNumberOfReportsPerEpoch = 3
	// Per-object header overhead added to billed container sizes.
	objectBillingSize = 16 << 10

	migrationNotStarted = 0
	migrationInProgress = 1
	migrationDone       = 2

	migrationPhaseSummaries       = 0
	migrationPhaseContainerQuotas = 1
	migrationPhaseUserQuotas      = 2
)

// nolint:unused
func _deploy(data any, isUpdate bool) {
	if isUpdate {
		args := data.([]any)
		version := args[len(args)-1].(int)

		common.CheckVersion(version)

		return
	}

	netmapAddr := common.ResolveFSContract("netmap")
	containerAddr := common.ResolveFSContract("container")
	storage.LocalPut([]byte{netmapContractKey}, netmapAddr)
	storage.LocalPut([]byte{containerContractKey}, containerAddr)

	if !hasDataToMigrate(containerAddr) {
		storage.LocalPut([]byte{migrationStateKey}, convert.ToBytes(migrationDone))
	}

	runtime.Log("statistics contract initialized")
}

// Update updates contract source code and manifest. It can be invoked
// by committee only.
func Update(nefFile, manifest []byte, data any) {
	if !common.HasUpdateAccess() {
		panic("only committee can update contract")
	}

	contract.Call(interop.Hash160(management.Hash), "update",
		contract.All, nefFile, manifest, common.AppendVersion(data))
	runtime.Log("statistics contract updated")
}

// MigrationState returns the current migration state (0 = not started,
// 1 = in progress, 2 = done).
func MigrationState() int {
	v := storage.LocalGet([]byte{migrationStateKey})
	if v == nil {
		return migrationNotStarted
	}
	return convert.ToInteger(v)
}

// Migrate copies statistics and quota data from the Container contract in
// bounded batches and returns the resulting migration state (1 = in progress,
// 2 = done). It requires Alphabet witness and a positive limit bounding the
// number of storage writes per call (always completing at least one item).
// Each container's summary, owner space delta, node reports, and billing stats
// are migrated atomically before checking the limit and advancing the cursor.
func Migrate(limit int) int {
	if limit <= 0 {
		panic("non-positive limit")
	}

	common.CheckAlphabetWitness()

	state := MigrationState()
	if state == migrationDone {
		return migrationDone
	}
	if state == migrationNotStarted {
		storage.LocalPut([]byte{migrationStateKey}, convert.ToBytes(migrationInProgress))
	}

	containerAddr := getContainerContract()

	phase := getMigrationPhase()
	cursor := storage.LocalGet([]byte{migrationCursorKey})
	writes := 0

	if phase == migrationPhaseSummaries {
		it := contract.Call(containerAddr, "iterateAllReportSummaries", contract.ReadOnly).(iterator.Iterator)
		for iterator.Next(it) {
			item := iterator.Value(it).(summaryKV)
			if cursor != nil && bytesLessOrEqual(item.CID, cursor) {
				continue
			}
			if writes >= limit {
				saveMigrationProgress(migrationPhaseSummaries, cursor)
				return migrationInProgress
			}

			storage.LocalPut(append([]byte{reportsSummaryPrefix}, item.CID...), std.Serialize(item.Summary))
			writes++

			if item.Summary.ContainerSize != 0 {
				owner := getContainerOwner(containerAddr, item.CID)
				updateUserTakenSpace(scriptHashToAddress(owner), int(item.Summary.ContainerSize))
				writes++
			}

			repIt := contract.Call(containerAddr, "iterateReports", contract.ReadOnly, item.CID).(iterator.Iterator)
			for iterator.Next(repIt) {
				rep := iterator.Value(repIt).(ContainerNodeReport)
				if len(rep.PublicKey) != interop.PublicKeyCompressedLen {
					continue
				}
				nodeAcc := contract.CreateStandardAccount(rep.PublicKey)
				storage.LocalPut(append(append([]byte{reportersPrefix}, item.CID...), nodeAcc...), std.Serialize(rep))
				writes++
			}

			billIt := contract.Call(containerAddr, "iterateBillingStats", contract.ReadOnly, item.CID).(iterator.Iterator)
			for iterator.Next(billIt) {
				stat := iterator.Value(billIt).(ContainerEpochBillingStat)
				if len(stat.Account) != interop.Hash160Len {
					continue
				}
				storage.LocalPut(append(append([]byte{billingInfoPrefix}, item.CID...), stat.Account...), std.Serialize(stat))
				writes++
			}

			cursor = item.CID
		}

		phase = migrationPhaseContainerQuotas
		cursor = nil
	}

	if phase == migrationPhaseContainerQuotas {
		it := contract.Call(containerAddr, "iterateContainerQuotas", contract.ReadOnly).(iterator.Iterator)
		for iterator.Next(it) {
			item := iterator.Value(it).(containerQuotaKV)
			if cursor != nil && bytesLessOrEqual(item.CID, cursor) {
				continue
			}
			if writes >= limit {
				saveMigrationProgress(migrationPhaseContainerQuotas, cursor)
				return migrationInProgress
			}

			storage.LocalPut(containerQuotaKey(item.CID), std.Serialize(item.Quota))
			writes++
			cursor = item.CID
		}

		phase = migrationPhaseUserQuotas
		cursor = nil
	}

	if phase == migrationPhaseUserQuotas {
		it := contract.Call(containerAddr, "iterateUserQuotas", contract.ReadOnly).(iterator.Iterator)
		for iterator.Next(it) {
			kv := iterator.Value(it).(storage.KeyValue)
			if len(kv.Key) != common.NeoFSUserAccountLength {
				continue
			}
			if cursor != nil && bytesLessOrEqual(kv.Key, cursor) {
				continue
			}
			if writes >= limit {
				saveMigrationProgress(migrationPhaseUserQuotas, cursor)
				return migrationInProgress
			}

			storage.LocalPut(userQuotaKey(kv.Key), kv.Value)
			writes++
			cursor = kv.Key
		}
	}

	finishMigration()
	return migrationDone
}

// PutContainerReport saves a container state report submitted by a storage node
// belonging to the container. It verifies witness of pubKey unless invoked by
// the Container contract.
//
// If the container does not exist, PutContainerReport panics with
// [cst.NotFoundError] (or [cst.ErrorDeleted] if removed).
func PutContainerReport(cid interop.Hash256, sizeBytes, objsNumber uint64, pubKey interop.PublicKey) {
	requireMigrationDone()

	containerAddr := getContainerContract()
	if !runtime.GetCallingScriptHash().Equals(containerAddr) {
		common.CheckWitness(pubKey)
	}

	owner := scriptHashToAddress(getContainerOwner(containerAddr, cid))

	if !contract.Call(containerAddr, "hasNode", contract.ReadOnly, cid, pubKey).(bool) {
		currEpoch := contract.Call(getNetmapContract(), "epoch", contract.ReadOnly).(int)
		panic("method must be invoked by storage node from container: cid " + std.Base58Encode(cid) +
			", pubKey " + std.HexEncode(pubKey) + ", epoch " + std.Itoa10(currEpoch))
	}

	netmapContractAddr := getNetmapContract()
	currEpoch := uint64(contract.Call(netmapContractAddr, "epoch", contract.ReadOnly).(int))

	var (
		nodeAcc     = contract.CreateStandardAccount(pubKey)
		storageDiff int
		billingSize = sizeBytes + objsNumber*objectBillingSize
		currTime    = uint64(runtime.GetTime())

		summaryKey        = append([]byte{reportsSummaryPrefix}, cid...)
		reportsSummaryRaw = storage.LocalGet(summaryKey)
		summary           ContainerNodeReportSummary

		reportKey = append(append([]byte{reportersPrefix}, cid...), nodeAcc...)
		reportRaw = storage.LocalGet(reportKey)
		report    ContainerNodeReport

		billingStatKey = append(append([]byte{billingInfoPrefix}, cid...), nodeAcc...)
		billingStatRaw = storage.LocalGet(billingStatKey)
		billingStat    ContainerEpochBillingStat
	)
	if reportsSummaryRaw != nil {
		summary = std.Deserialize(reportsSummaryRaw).(ContainerNodeReportSummary)
	}
	if reportRaw != nil {
		report = std.Deserialize(reportRaw).(ContainerNodeReport)
	}
	if billingStatRaw != nil {
		billingStat = std.Deserialize(billingStatRaw).(ContainerEpochBillingStat)
	}
	billingStat.Account = nodeAcc

	if reportRaw == nil {
		storageDiff = int(sizeBytes)
		summary.ContainerSize += sizeBytes
		summary.NumberOfObjects += objsNumber

		report = ContainerNodeReport{
			PublicKey:       pubKey,
			NumberOfReports: 1,
			ContainerSize:   sizeBytes,
			NumberOfObjects: objsNumber,
			LastUpdateEpoch: currEpoch,
		}
		billingStat = ContainerEpochBillingStat{
			Account:                nodeAcc,
			LatestEpochAverageSize: billingSize,
			LatestContainerSize:    billingSize,
			LatestEpoch:            currEpoch,
			LastUpdateTime:         currTime,
		}
	} else {
		if report.LastUpdateEpoch == currEpoch && report.NumberOfReports == maxNumberOfReportsPerEpoch {
			panic("max number of reports (" + std.Itoa10(maxNumberOfReportsPerEpoch) + ") reached: cid " + std.Base58Encode(cid) +
				", pubKey " + std.HexEncode(pubKey) + ", epoch " + std.Itoa10(int(currEpoch)))
		}

		storageDiff = int(sizeBytes) - int(report.ContainerSize)

		summary.ContainerSize = summary.ContainerSize - report.ContainerSize + sizeBytes
		summary.NumberOfObjects = summary.NumberOfObjects - report.NumberOfObjects + objsNumber

		var (
			epochDuration = contract.Call(netmapContractAddr, "config", contract.ReadOnly, cst.EpochDurationKey).(int) * 1000
			lastEpochTick = contract.Call(netmapContractAddr, "lastEpochTime", contract.ReadOnly).(int)
			nextEpochTick = lastEpochTick + epochDuration
			epochRest     = nextEpochTick - int(currTime)
		)
		oldBillingSize := report.ContainerSize + report.NumberOfObjects*objectBillingSize
		if report.LastUpdateEpoch == currEpoch {
			billingStat.LatestEpochAverageSize = uint64(int(billingStat.LatestEpochAverageSize) + (int(billingSize)-int(oldBillingSize))*epochRest/epochDuration)
			billingStat.LastUpdateTime = currTime

			report.NumberOfReports += 1
		} else {
			billingStat.PreviousContainerSize = billingStat.LatestContainerSize
			billingStat.PreviousEpoch = billingStat.LatestEpoch
			billingStat.PreviousEpochAverageSize = billingStat.LatestEpochAverageSize
			billingStat.LastUpdateTime = currTime
			billingStat.LatestEpoch = currEpoch
			billingStat.LatestEpochAverageSize = uint64((int(oldBillingSize)*(int(currTime)-lastEpochTick) + int(billingSize)*epochRest) / epochDuration)

			report.LastUpdateEpoch = currEpoch
			report.NumberOfReports = 1
		}
		billingStat.LatestContainerSize = billingSize
		report.ContainerSize = sizeBytes
		report.NumberOfObjects = objsNumber
	}

	storage.LocalPut(reportKey, std.Serialize(report))
	storage.LocalPut(billingStatKey, std.Serialize(billingStat))

	updateUserTakenSpace(owner, storageDiff)

	storage.LocalPut(summaryKey, std.Serialize(summary))
	runtime.Log("saved container size report")
}

// GetTakenSpaceByUser returns total load space in all containers owned by user.
// If the user has no containers, it returns 0.
func GetTakenSpaceByUser(user []byte) uint64 {
	requireMigrationDone()
	return uint64(getTakenSpaceByKey(userTotalStorageKey(user)))
}

// GetContainerNodeReportSummary returns the sum of object count and occupied
// volume reported by storage nodes via [PutContainerReport].
//
// If the container does not exist, it panics with [cst.NotFoundError] (or
// [cst.ErrorDeleted] if removed). If no reports were claimed, it returns zero
// values.
func GetContainerNodeReportSummary(cid interop.Hash256) ContainerNodeReportSummary {
	requireMigrationDone()
	requireContainerExists(cid)

	cnrSummaryRaw := storage.LocalGet(append([]byte{reportsSummaryPrefix}, cid...))
	if cnrSummaryRaw == nil {
		return ContainerNodeReportSummary{}
	}

	return std.Deserialize(cnrSummaryRaw).(ContainerNodeReportSummary)
}

// GetContainerReportByNode returns the latest report submitted by the node with
// pubKey for the specified container.
//
// If the container does not exist, it panics with [cst.NotFoundError] (or
// [cst.ErrorDeleted] if removed). If no reports were claimed, it returns zero
// values.
func GetContainerReportByNode(cid interop.Hash256, pubKey interop.PublicKey) ContainerNodeReport {
	requireMigrationDone()
	requireContainerExists(cid)

	key := append([]byte{reportersPrefix}, cid...)
	key = append(key, contract.CreateStandardAccount(pubKey)...)
	return getReportByKey(key)
}

// GetContainerReportByAccount returns the latest report submitted by the node
// with acc for the specified container.
//
// If the container does not exist, it panics with [cst.NotFoundError] (or
// [cst.ErrorDeleted] if removed). If no reports were claimed, it returns zero
// values.
func GetContainerReportByAccount(cid interop.Hash256, acc interop.Hash160) ContainerNodeReport {
	requireMigrationDone()
	requireContainerExists(cid)
	if len(acc) != interop.Hash160Len {
		panic("invalid account")
	}

	key := append([]byte{reportersPrefix}, cid...)
	key = append(key, acc...)
	return getReportByKey(key)
}

// IterateContainerReports returns an iterator over node reports submitted for
// cid.
func IterateContainerReports(cid interop.Hash256) iterator.Iterator {
	requireMigrationDone()
	if len(cid) != interop.Hash256Len {
		panic(cst.ErrorInvalidContainerID)
	}

	return storage.LocalFind(append([]byte{reportersPrefix}, cid...), storage.ValuesOnly|storage.DeserializeValues)
}

// GetContainerBillingStatByNode returns billing statistics based on reports
// submitted via [PutContainerReport].
//
// If the container does not exist, it panics with [cst.NotFoundError] (or
// [cst.ErrorDeleted] if removed). If no reports were claimed, it returns zero
// values.
func GetContainerBillingStatByNode(cid interop.Hash256, pubKey interop.PublicKey) ContainerEpochBillingStat {
	requireMigrationDone()
	requireContainerExists(cid)

	key := append([]byte{billingInfoPrefix}, cid...)
	key = append(key, contract.CreateStandardAccount(pubKey)...)
	reportRaw := storage.LocalGet(key)
	if reportRaw != nil {
		return std.Deserialize(reportRaw).(ContainerEpochBillingStat)
	}

	return ContainerEpochBillingStat{}
}

// IterateContainerBillingStats returns an iterator over container billing
// statistics.
func IterateContainerBillingStats(cid interop.Hash256) iterator.Iterator {
	requireMigrationDone()
	if len(cid) != interop.Hash256Len {
		panic(cst.ErrorInvalidContainerID)
	}

	return storage.LocalFind(append([]byte{billingInfoPrefix}, cid...), storage.ValuesOnly|storage.DeserializeValues)
}

// IterateAllContainerReportSummaries returns an iterator over all container
// report summaries. Items are key-value pairs of container ID and
// [ContainerNodeReportSummary].
func IterateAllContainerReportSummaries() iterator.Iterator {
	requireMigrationDone()
	return storage.LocalFind([]byte{reportsSummaryPrefix}, storage.RemovePrefix|storage.DeserializeValues)
}

// SetSoftContainerQuota sets soft size quota for cID. Non-positive size removes
// the limitation. Call must be signed by cID's owner or Alphabet depending on
// network configuration.
func SetSoftContainerQuota(cID interop.Hash256, size uint64) {
	setContainerQuota(cID, size, false)
}

// SetHardContainerQuota sets hard size quota for cID. Non-positive size removes
// the limitation. Call must be signed by cID's owner or Alphabet depending on
// network configuration.
func SetHardContainerQuota(cID interop.Hash256, size uint64) {
	setContainerQuota(cID, size, true)
}

func setContainerQuota(cID interop.Hash256, size uint64, hard bool) {
	requireMigrationDone()
	if len(cID) != interop.Hash256Len {
		panic(cst.ErrorInvalidContainerID)
	}

	containerAddr := getContainerContract()
	owner := getContainerOwner(containerAddr, cID)
	if !runtime.GetCallingScriptHash().Equals(containerAddr) {
		checkQuotaSigner(owner)
	}

	var q Quota
	v := storage.LocalGet(containerQuotaKey(cID))
	if v != nil {
		q = std.Deserialize(v).(Quota)
	}
	if hard {
		q.HardLimit = size
	} else {
		q.SoftLimit = size
	}

	storage.LocalPut(containerQuotaKey(cID), std.Serialize(q))
	runtime.Notify("ContainerQuotaSet", cID, size, hard)
}

// ContainerQuota returns the size quota set for cID, or zero limits if none is
// set. Panics if cID is invalid or container does not exist.
func ContainerQuota(cID interop.Hash256) Quota {
	requireMigrationDone()
	if len(cID) != interop.Hash256Len {
		panic(cst.ErrorInvalidContainerID)
	}
	requireContainerExists(cID)

	v := storage.LocalGet(containerQuotaKey(cID))
	if v == nil {
		return Quota{}
	}

	return std.Deserialize(v).(Quota)
}

// SetSoftUserQuota sets soft size quota across all containers owned by user.
// Non-positive size removes the limitation.
func SetSoftUserQuota(user []byte, size uint64) {
	setUserQuota(user, size, false)
}

// SetHardUserQuota sets hard size quota across all containers owned by user.
// Non-positive size removes the limitation.
func SetHardUserQuota(user []byte, size uint64) {
	setUserQuota(user, size, true)
}

func setUserQuota(user []byte, size uint64, hard bool) {
	requireMigrationDone()
	if len(user) != common.NeoFSUserAccountLength {
		panic("invalid user id")
	}

	if !runtime.GetCallingScriptHash().Equals(getContainerContract()) {
		checkQuotaSigner(common.WalletToScriptHash(user))
	}

	var q Quota
	v := storage.LocalGet(userQuotaKey(user))
	if v != nil {
		q = std.Deserialize(v).(Quota)
	}
	if hard {
		q.HardLimit = size
	} else {
		q.SoftLimit = size
	}

	storage.LocalPut(userQuotaKey(user), std.Serialize(q))
	runtime.Notify("UserQuotaSet", user, size, hard)
}

// UserQuota returns the size quota set for user across all owned containers,
// or zero limits if none is set.
func UserQuota(user []byte) Quota {
	requireMigrationDone()
	if len(user) != common.NeoFSUserAccountLength {
		panic("invalid user id")
	}

	v := storage.LocalGet(userQuotaKey(user))
	if v == nil {
		return Quota{}
	}

	return std.Deserialize(v).(Quota)
}

// RemoveContainer deletes statistics, billing data, and quota stored for a
// removed container and subtracts its reported size from owner's total space.
// Call must be witnessed by Alphabet unless invoked by the Container contract.
func RemoveContainer(cid interop.Hash256, owner []byte) {
	requireMigrationDone()
	checkContainerOrAlphabet()

	if len(cid) != interop.Hash256Len {
		panic(cst.ErrorInvalidContainerID)
	}
	if len(owner) != common.NeoFSUserAccountLength {
		panic("invalid owner")
	}

	summaryKey := append([]byte{reportsSummaryPrefix}, cid...)
	if summaryRaw := storage.LocalGet(summaryKey); summaryRaw != nil {
		rSummary := std.Deserialize(summaryRaw).(ContainerNodeReportSummary)
		updateUserTakenSpace(owner, -int(rSummary.ContainerSize))
	}

	deleteByPrefix(append([]byte{reportersPrefix}, cid...))
	deleteByPrefix(append([]byte{billingInfoPrefix}, cid...))
	storage.LocalDelete(containerQuotaKey(cid))
	storage.LocalDelete(summaryKey)
}

// RemoveContainerNodeReports deletes reports of storage nodes that left cid and
// updates container summary and owner's total space. Call must be witnessed by
// Alphabet unless invoked by the Container contract.
func RemoveContainerNodeReports(cid interop.Hash256, owner []byte, nodes []interop.Hash160) {
	requireMigrationDone()
	checkContainerOrAlphabet()

	if len(cid) != interop.Hash256Len {
		panic(cst.ErrorInvalidContainerID)
	}
	if len(owner) != common.NeoFSUserAccountLength {
		panic("invalid owner")
	}

	var (
		spaceDiff int
		objsDiff  int
	)
	for i := range nodes {
		if len(nodes[i]) != interop.Hash160Len {
			panic("invalid account")
		}
		reportKey := append(append([]byte{reportersPrefix}, cid...), nodes[i]...)
		if reportRaw := storage.LocalGet(reportKey); reportRaw != nil {
			report := std.Deserialize(reportRaw).(ContainerNodeReport)
			spaceDiff -= int(report.ContainerSize)
			objsDiff -= int(report.NumberOfObjects)
			storage.LocalDelete(reportKey)
		}
	}

	if spaceDiff != 0 || objsDiff != 0 {
		summaryKey := append([]byte{reportsSummaryPrefix}, cid...)
		if summaryRaw := storage.LocalGet(summaryKey); summaryRaw != nil {
			rSummary := std.Deserialize(summaryRaw).(ContainerNodeReportSummary)
			rSummary.ContainerSize = uint64(int(rSummary.ContainerSize) + spaceDiff)
			rSummary.NumberOfObjects = uint64(int(rSummary.NumberOfObjects) + objsDiff)
			storage.LocalPut(summaryKey, std.Serialize(rSummary))
		}
		updateUserTakenSpace(owner, spaceDiff)
	}
}

// TransferContainer moves reported space for cid from the previous owner to the
// new owner. It can only be invoked by the Container contract.
func TransferContainer(cid interop.Hash256, from, to []byte) {
	requireMigrationDone()

	if !runtime.GetCallingScriptHash().Equals(getContainerContract()) {
		panic("only container contract can transfer container statistics")
	}
	if len(cid) != interop.Hash256Len {
		panic(cst.ErrorInvalidContainerID)
	}
	if len(from) != common.NeoFSUserAccountLength || len(to) != common.NeoFSUserAccountLength {
		panic("invalid owner")
	}

	if summaryRaw := storage.LocalGet(append([]byte{reportsSummaryPrefix}, cid...)); summaryRaw != nil {
		summary := std.Deserialize(summaryRaw).(ContainerNodeReportSummary)
		updateUserTakenSpace(from, -int(summary.ContainerSize))
		updateUserTakenSpace(to, int(summary.ContainerSize))
	}
}

// Version returns the version of the contract.
func Version() int {
	return common.Version
}

// checkContainerOrAlphabet relies on the Container contract to check Alphabet
// witness before it calls, so that transaction signers don't have to extend the
// witness scope to this contract.
func checkContainerOrAlphabet() {
	if !runtime.GetCallingScriptHash().Equals(getContainerContract()) {
		common.CheckAlphabetWitness()
	}
}

func getNetmapContract() interop.Hash160 {
	return interop.Hash160(storage.LocalGet([]byte{netmapContractKey}))
}

func getContainerContract() interop.Hash160 {
	return interop.Hash160(storage.LocalGet([]byte{containerContractKey}))
}

func getMigrationPhase() int {
	v := storage.LocalGet([]byte{migrationPhaseKey})
	if v == nil {
		return migrationPhaseSummaries
	}
	return convert.ToInteger(v)
}

func requireMigrationDone() {
	if MigrationState() != migrationDone {
		panic("statistics migration is not complete")
	}
}

func saveMigrationProgress(phase int, cursor []byte) {
	storage.LocalPut([]byte{migrationPhaseKey}, convert.ToBytes(phase))
	if cursor != nil {
		storage.LocalPut([]byte{migrationCursorKey}, cursor)
	} else {
		storage.LocalDelete([]byte{migrationCursorKey})
	}
}

func finishMigration() {
	storage.LocalDelete([]byte{migrationPhaseKey})
	storage.LocalDelete([]byte{migrationCursorKey})
	storage.LocalPut([]byte{migrationStateKey}, convert.ToBytes(migrationDone))
}

// nolint:unused
func hasDataToMigrate(containerAddr interop.Hash160) bool {
	it := contract.Call(containerAddr, "iterateAllReportSummaries", contract.ReadOnly).(iterator.Iterator)
	if iterator.Next(it) {
		return true
	}

	it = contract.Call(containerAddr, "iterateContainerQuotas", contract.ReadOnly).(iterator.Iterator)
	if iterator.Next(it) {
		return true
	}

	it = contract.Call(containerAddr, "iterateUserQuotas", contract.ReadOnly).(iterator.Iterator)
	for iterator.Next(it) {
		kv := iterator.Value(it).(storage.KeyValue)
		if len(kv.Key) == common.NeoFSUserAccountLength {
			return true
		}
	}

	return false
}

func getContainerOwner(containerAddr interop.Hash160, cid interop.Hash256) interop.Hash160 {
	return contract.Call(containerAddr, "ownerOf", contract.ReadOnly, cid).(interop.Hash160)
}

func requireContainerExists(cid interop.Hash256) {
	getContainerOwner(getContainerContract(), cid)
}

func checkQuotaSigner(userScriptHash []byte) {
	vRaw := contract.Call(getNetmapContract(), "config", contract.ReadOnly, cst.AlphabetManagesQuotasKey)
	if vRaw == nil || !vRaw.(bool) {
		common.CheckOwnerWitness(userScriptHash)
	} else {
		common.CheckAlphabetWitness()
	}
}

func getTakenSpaceByKey(key []byte) int {
	v := storage.LocalGet(key)
	if v == nil {
		return 0
	}
	return convert.ToInteger(v)
}

func updateUserTakenSpace(owner []byte, diff int) {
	if diff == 0 {
		return
	}
	usrSpaceKey := userTotalStorageKey(owner)
	usrSpaceVal := getTakenSpaceByKey(usrSpaceKey) + diff
	if usrSpaceVal > 0 {
		storage.LocalPut(usrSpaceKey, convert.ToBytes(usrSpaceVal))
	} else {
		storage.LocalDelete(usrSpaceKey)
	}
}

func getReportByKey(key []byte) ContainerNodeReport {
	reportRaw := storage.LocalGet(key)
	if reportRaw != nil {
		return std.Deserialize(reportRaw).(ContainerNodeReport)
	}
	return ContainerNodeReport{}
}

func deleteByPrefix(prefix []byte) {
	it := storage.LocalFind(prefix, storage.KeysOnly)
	for iterator.Next(it) {
		storage.LocalDelete(iterator.Value(it).([]byte))
	}
}

func containerQuotaKey(cID interop.Hash256) []byte {
	return append([]byte{containerQuotaPrefix}, cID...)
}

func userQuotaKey(user []byte) []byte {
	return append([]byte{userQuotaPrefix}, user...)
}

func userTotalStorageKey(user []byte) []byte {
	return append([]byte{userLoadPrefix}, user...)
}

func scriptHashToAddress(h interop.Hash160) []byte {
	addr := make([]byte, common.NeoFSUserAccountLength)
	addr[0] = byte(runtime.GetAddressVersion())
	copy(addr[1:], h)

	sh := crypto.Sha256(addr[:1+interop.Hash160Len])

	copy(addr[1+interop.Hash160Len:], crypto.Sha256(sh))

	return addr
}

func bytesLessOrEqual(a, b []byte) bool {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) <= len(b)
}
