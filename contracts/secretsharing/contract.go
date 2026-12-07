package secretsharing

import (
	"github.com/nspcc-dev/neo-go/pkg/interop"
	"github.com/nspcc-dev/neo-go/pkg/interop/contract"
	"github.com/nspcc-dev/neo-go/pkg/interop/iterator"
	"github.com/nspcc-dev/neo-go/pkg/interop/native/crypto"
	"github.com/nspcc-dev/neo-go/pkg/interop/native/management"
	"github.com/nspcc-dev/neo-go/pkg/interop/native/std"
	"github.com/nspcc-dev/neo-go/pkg/interop/runtime"
	"github.com/nspcc-dev/neo-go/pkg/interop/storage"
	"github.com/nspcc-dev/neofs-contract/common"
)

const (
	recordPrefix    = 1
	committeePrefix = 2
	requestPrefix   = 3
	sharePrefix     = 4
	idSize          = 16
	maxCiphertext   = 4096
	maxCapsule      = 4096
	maxShareSize    = 1024
	maxCommittee    = 32
	requestLifetime = 5 * 60 * 1000 // milliseconds
)

type record struct {
	Deadline   int
	Ciphertext []byte
	Capsule    []byte
	Committee  []byte
	Issuer     interop.Hash160
	Group      string
	GroupOwner interop.Hash160
}

// ThresholdSnapshot is the recovery data approved for a recipient.
type ThresholdSnapshot struct {
	Version    int
	Ciphertext []byte
	Capsule    []byte
	Committee  []byte
	Issuer     interop.Hash160
	Group      string
}

// ShareRequest identifies the record, recipient, and expiry of a request.
// Deadline is a Unix timestamp in milliseconds.
type ShareRequest struct {
	RecordID  []byte
	Recipient interop.Hash160
	PublicKey interop.PublicKey
	Deadline  int
}

// nolint:unused
func _deploy(data any, isUpdate bool) {
	if isUpdate {
		args := data.([]any)
		common.CheckVersion(args[len(args)-1].(int))
	}
}

// Update upgrades the contract. Only the Neo committee can invoke it.
func Update(nefFile, manifest []byte, data any) {
	if !common.HasUpdateAccess() {
		panic("only committee can update contract")
	}
	contract.Call(interop.Hash160(management.Hash), "update", contract.All, nefFile, manifest, common.AppendVersion(data))
}

// Version returns the version of the contract.
func Version() int { return common.Version }

// RegisterCommittee binds a committee commitment to the transaction signer at
// each share index. Only the Neo committee can register a roster.
func RegisterCommittee(commitment []byte, members []interop.Hash160) {
	if !common.HasUpdateAccess() {
		panic("only committee can register a roster")
	}
	key := committeeKey(commitment)
	if storage.LocalGet(key) != nil {
		panic("committee already registered")
	}
	if len(members) < 2 || len(members) > maxCommittee {
		panic("invalid committee size")
	}
	for i, m := range members {
		if len(m) != interop.Hash160Len {
			panic("invalid committee member")
		}
		for j := range i {
			if m.Equals(members[j]) {
				panic("duplicate committee member")
			}
		}
	}
	storage.LocalPut(key, std.Serialize(members))
}

// GetCommitteeMember returns the registered signer at a committee share index.
func GetCommitteeMember(commitment []byte, index int) interop.Hash160 {
	raw := storage.LocalGet(committeeKey(commitment))
	if raw == nil {
		panic("committee not registered")
	}
	members := std.Deserialize(raw).([]interop.Hash160)
	if index < 0 || index >= len(members) {
		panic("invalid committee member index")
	}
	return members[index]
}

// CreateThreshold stores a ciphertext and its immutable v1 recovery capsule.
// The issuer witnesses the write and selects the NNS group; the contract pins
// its current owner. The record ID is the first 16 bytes of SHA-256 over the
// issuer's big-endian script hash and the 16-byte nonce.
// Deadline is a Unix timestamp in milliseconds, like the NNS expiration.
func CreateThreshold(nonce []byte, issuer interop.Hash160, group string, deadline int, ciphertext, capsule, committee []byte) {
	if len(nonce) != idSize {
		panic("invalid record nonce")
	}
	if len(issuer) != interop.Hash160Len || !runtime.CheckWitness(issuer) {
		panic("issuer witness required")
	}
	if len(capsule) == 0 || len(capsule) > maxCapsule || len(committee) != 32 {
		panic("invalid recovery metadata")
	}
	if storage.LocalGet(committeeKey(committee)) == nil {
		panic("committee not registered")
	}
	if len(ciphertext) == 0 || len(ciphertext) > maxCiphertext {
		panic("invalid ciphertext size")
	}
	id := crypto.Sha256(append([]byte(issuer), nonce...))[:idSize]
	key := recordKey(id)
	if storage.LocalGet(key) != nil {
		panic("record already exists")
	}
	if deadline <= int(runtime.GetTime()) {
		panic("record expired")
	}
	owner, expiration := groupPolicy(common.InferNNSHash(), group)
	if deadline > expiration {
		panic("deadline exceeds domain expiration")
	}
	storage.LocalPut(key, std.Serialize(record{
		Deadline: deadline, Ciphertext: ciphertext, Capsule: capsule, Committee: committee,
		Issuer: issuer, Group: group, GroupOwner: owner,
	}))
}

// GetThreshold returns the record if the recipient is authorized at this
// snapshot. Contract storage is public.
func GetThreshold(id []byte, recipient interop.Hash160, pub interop.PublicKey) *ThresholdSnapshot {
	checkRecipient(recipient, pub)
	r := authorizedRecord(id, recipient)
	return &ThresholdSnapshot{
		Version: 1, Ciphertext: r.Ciphertext, Capsule: r.Capsule, Committee: r.Committee,
		Issuer: r.Issuer, Group: r.Group,
	}
}

// RequestShare opens one request per transaction. Its ID is the transaction
// hash; responses can be published until the request or record expires.
func RequestShare(id []byte, recipient interop.Hash160, pub interop.PublicKey) interop.Hash256 {
	checkRecipient(recipient, pub)
	if !runtime.CheckWitness(recipient) {
		panic("recipient witness required")
	}
	r := authorizedRecord(id, recipient)
	requestID := runtime.GetScriptContainer().Hash
	key := requestKey(requestID)
	if storage.LocalGet(key) != nil {
		panic("request already exists")
	}
	deadline := min(int(runtime.GetTime())+requestLifetime, r.Deadline)
	storage.LocalPut(key, std.Serialize(ShareRequest{RecordID: id, Recipient: recipient, PublicKey: pub, Deadline: deadline}))
	runtime.Notify("ShareRequested", requestID)
	return requestID
}

// GetShareRequest returns the data needed by responders and recipients. It
// remains readable until pruned, even after its deadline.
func GetShareRequest(id interop.Hash256) ShareRequest {
	return loadRequest(id)
}

// SubmitShare records one encrypted response from a registered participant.
// Responders must check authorization before broadcasting: transaction
// arguments are public even if execution faults.
func SubmitShare(id interop.Hash256, index int, encrypted []byte) {
	if len(encrypted) == 0 || len(encrypted) > maxShareSize {
		panic("invalid encrypted share size")
	}
	request := loadRequest(id)
	if request.Deadline <= int(runtime.GetTime()) {
		panic("request expired")
	}
	r := authorizedRecord(request.RecordID, request.Recipient)
	members := std.Deserialize(storage.LocalGet(committeeKey(r.Committee))).([]interop.Hash160)
	if index < 0 || index >= len(members) || !runtime.CheckWitness(members[index]) {
		panic("share issuer witness required")
	}
	key := shareKey(id, index)
	if storage.LocalGet(key) != nil {
		panic("share already submitted")
	}
	storage.LocalPut(key, encrypted)
}

// HasShare reports whether the participant at index has already responded.
func HasShare(id interop.Hash256, index int) bool {
	return storage.LocalGet(shareKey(id, index)) != nil
}

// GetShares returns the encrypted responses in share-index order. While the
// request is stored, responses are public regardless of its expiration.
func GetShares(id interop.Hash256) [][]byte {
	_ = loadRequest(id)
	it := storage.LocalFind(sharesKey(id), storage.ValuesOnly)
	shares := [][]byte{}
	for iterator.Next(it) {
		shares = append(shares, iterator.Value(it).([]byte))
	}
	return shares
}

// PruneShareRequest removes an expired request and its responses from active
// storage. This does not erase the transaction history.
func PruneShareRequest(id interop.Hash256) {
	r := loadRequest(id)
	if r.Deadline > int(runtime.GetTime()) {
		panic("request not expired")
	}
	it := storage.LocalFind(sharesKey(id), storage.KeysOnly)
	for iterator.Next(it) {
		storage.LocalDelete(iterator.Value(it).([]byte))
	}
	storage.LocalDelete(requestKey(id))
}

// PruneRecord removes an expired record's payload from active storage. Anyone
// can invoke it. The ID remains reserved and transaction history is unchanged.
func PruneRecord(id []byte) {
	key := recordKey(id)
	if loadRecord(key).Deadline > int(runtime.GetTime()) {
		panic("record not expired")
	}
	storage.LocalPut(key, []byte{})
}

func loadRecord(key []byte) record {
	raw := storage.LocalGet(key)
	if len(raw) == 0 {
		panic("record not found")
	}
	return std.Deserialize(raw).(record)
}

func authorizedRecord(id []byte, recipient interop.Hash160) record {
	r := loadRecord(recordKey(id))
	if r.Deadline <= int(runtime.GetTime()) {
		panic("record expired")
	}
	nns := common.InferNNSHash()
	owner, _ := groupPolicy(nns, r.Group)
	if !owner.Equals(r.GroupOwner) {
		panic("unexpected domain owner")
	}
	if !contract.Call(nns, "hasNeoRecord", contract.ReadOnly, r.Group, recipient).(bool) {
		panic("recipient is not a member")
	}
	return r
}

func checkRecipient(recipient interop.Hash160, pub interop.PublicKey) {
	if len(recipient) != interop.Hash160Len || len(pub) != interop.PublicKeyCompressedLen ||
		!interop.Hash160(contract.CreateStandardAccount(pub)).Equals(recipient) {
		panic("recipient key mismatch")
	}
}

func committeeKey(commitment []byte) []byte {
	if len(commitment) != 32 {
		panic("invalid committee commitment")
	}
	return append([]byte{committeePrefix}, commitment...)
}

func requestKey(id interop.Hash256) []byte {
	if len(id) != interop.Hash256Len {
		panic("invalid request ID")
	}
	return append([]byte{requestPrefix}, id...)
}

func sharesKey(id interop.Hash256) []byte {
	if len(id) != interop.Hash256Len {
		panic("invalid request ID")
	}
	return append([]byte{sharePrefix}, id...)
}

func shareKey(id interop.Hash256, index int) []byte {
	if index < 0 || index >= maxCommittee {
		panic("invalid share index")
	}
	return append(sharesKey(id), byte(index))
}

func loadRequest(id interop.Hash256) ShareRequest {
	raw := storage.LocalGet(requestKey(id))
	if raw == nil {
		panic("request not found")
	}
	return std.Deserialize(raw).(ShareRequest)
}

// groupPolicy checks the current state only. It cannot detect past delegation.
func groupPolicy(nns interop.Hash160, group string) (interop.Hash160, int) {
	name := []byte(group)
	owner := contract.Call(nns, "ownerOf", contract.ReadOnly, name).(interop.Hash160)
	props := contract.Call(nns, "properties", contract.ReadOnly, name).(map[string]any)
	if props["admin"] != nil {
		panic("domain has a delegated admin")
	}
	return owner, props["expiration"].(int)
}

func recordKey(id []byte) []byte {
	if len(id) != idSize {
		panic("invalid record ID")
	}
	return append([]byte{recordPrefix}, id...)
}
