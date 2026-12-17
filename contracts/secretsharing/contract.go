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
	dkgStateKey     = 5
	dkgPacketPrefix = 6
	descriptorKey   = 7
	idSize          = 16
	maxCiphertext   = 4096
	maxCapsule      = 4096
	maxShareSize    = 1024
	maxCommittee    = 255           // uint8 roster size and the positive bits of a NeoVM Integer.
	requestLifetime = 5 * 60 * 1000 // milliseconds
)

const (
	dkgKeys          = 1
	dkgDeals         = 2
	dkgResponses     = 3
	dkgConfirmations = 4
	dkgActive        = 5

	dkgPointSize      = 65                     // Uncompressed P-256 point.
	dkgSignatureSize  = dkgPointSize + 32      // Schnorr point and scalar.
	dkgDealSize       = dkgPointSize + 32 + 16 // ECIES point, encrypted scalar and tag.
	maxDescriptorSize = 32 << 10               // Includes a verification point for every member.
	maxDKGDuration    = 24 * 60 * 60 * 1000    // Milliseconds.
)

// DKGState describes the initial ceremony. Phase is 0 before startup, then
// 1 (keys), 2 (deals), 3 (responses), 4 (confirmations) or 5 (active).
// Bit i of Submitted records member i's submission in the current phase.
type DKGState struct {
	ID        interop.Hash256
	Phase     int
	Deadline  int
	Members   []interop.Hash160
	Submitted int
}

// ActiveCommittee contains the exact descriptor agreed by all members
// and its SHA-256 digest in the byte order expected by CreateThreshold.
type ActiveCommittee struct {
	Descriptor []byte
	Commitment []byte
}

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

// StartDKG starts a unanimous ceremony or replaces an expired attempt.
// It snapshots the Alphabet's standard accounts in Neo committee order.
// The transaction hash identifies the attempt. Deadline is Unix time in ms,
// at most 24 hours after the current block, since only expired attempts can be replaced.
func StartDKG(deadline int) interop.Hash256 {
	if !common.HasUpdateAccess() {
		panic("only committee can start DKG")
	}
	now := int(runtime.GetTime())
	s := GetDKG()
	if s.Phase == dkgActive {
		panic("committee already active")
	}
	if s.Deadline > now {
		panic("DKG in progress")
	}
	if deadline <= now || deadline > now+maxDKGDuration {
		panic("invalid DKG deadline")
	}
	alphabet := common.AlphabetNodes()
	if len(alphabet) == 0 || len(alphabet) > maxCommittee {
		panic("invalid committee size")
	}
	members := make([]interop.Hash160, len(alphabet))
	for i, key := range alphabet {
		members[i] = interop.Hash160(contract.CreateStandardAccount(key))
	}
	if s.Phase != 0 {
		clearDKGPackets()
		storage.LocalDelete([]byte{descriptorKey})
	}
	id := runtime.GetScriptContainer().Hash
	saveDKG(DKGState{ID: id, Phase: dkgKeys, Deadline: deadline, Members: members})
	return id
}

// GetDKG returns the latest attempt, including an expired or active one.
func GetDKG() DKGState {
	raw := storage.LocalGet([]byte{dkgStateKey})
	if raw == nil {
		return DKGState{ID: make([]byte, interop.Hash256Len), Members: []interop.Hash160{}}
	}
	return std.Deserialize(raw).(DKGState)
}

func saveDKG(s DKGState) {
	storage.LocalPut([]byte{dkgStateKey}, std.Serialize(s))
	if s.Submitted == 0 {
		runtime.Notify("DKGPhaseChanged", s.ID, s.Phase)
	}
}

// SubmitDKGKey publishes the participant's session-specific P-256 key.
func SubmitDKGKey(id interop.Hash256, index int, key []byte) {
	if len(key) != dkgPointSize || key[0] != 4 {
		panic("invalid DKG key")
	}
	submitDKG(id, dkgKeys, index, key)
}

// SubmitDKGDeals publishes the polynomial commitments, an encrypted deal for
// each other participant in roster order and the dealer's signature.
func SubmitDKGDeals(id interop.Hash256, index int, payload []byte) {
	submitDKG(id, dkgDeals, index, payload)
}

// SubmitDKGResponse publishes a signature over all positive responses.
// Participants verify the signatures and abort on any complaint.
func SubmitDKGResponse(id interop.Hash256, index int, signature []byte) {
	if len(signature) != dkgSignatureSize {
		panic("invalid DKG response")
	}
	submitDKG(id, dkgResponses, index, signature)
}

// ConfirmDKG attests to the participant's locally derived descriptor after
// persisting its share. Only the last matching confirmation activates it.
func ConfirmDKG(id interop.Hash256, index int, descriptor []byte) {
	if len(descriptor) == 0 || len(descriptor) > maxDescriptorSize {
		panic("invalid committee descriptor")
	}
	submitDKG(id, dkgConfirmations, index, descriptor)
}

func submitDKG(id interop.Hash256, phase, index int, payload []byte) {
	s := GetDKG()
	if !s.ID.Equals(id) || s.Phase != phase {
		panic("unexpected DKG session or phase")
	}
	if s.Deadline <= int(runtime.GetTime()) {
		panic("DKG expired")
	}
	size := len(s.Members)
	if phase == dkgDeals {
		threshold := size*2/3 + 1
		if len(payload) != threshold*dkgPointSize+(size-1)*dkgDealSize+dkgSignatureSize {
			panic("invalid DKG deals")
		}
	}
	if index < 0 || index >= size || !runtime.CheckWitness(s.Members[index]) {
		panic("DKG member witness required")
	}
	bit := 1 << index
	if s.Submitted&bit != 0 {
		panic("DKG slot already filled")
	}
	if phase == dkgConfirmations {
		if s.Submitted == 0 {
			storage.LocalPut([]byte{descriptorKey}, payload)
		} else if !crypto.Sha256(payload).Equals(crypto.Sha256(storage.LocalGet([]byte{descriptorKey}))) {
			panic("committee descriptor mismatch")
		}
	} else {
		storage.LocalPut(dkgPacketKey(phase, index), payload)
	}
	s.Submitted |= bit
	// Avoid computing 1<<255, which overflows NeoVM's signed Integer.
	high := 1 << (size - 1)
	if s.Submitted == high|(high-1) {
		s.Phase++
		s.Submitted = 0
		if s.Phase == dkgActive {
			key := committeeKey(crypto.Sha256(payload))
			if storage.LocalGet(key) != nil {
				panic("committee already registered")
			}
			storage.LocalPut(key, std.Serialize(s.Members))
			clearDKGPackets()
		}
	}
	saveDKG(s)
}

// GetDKGPacket returns a key, deal bundle or response until activation or restart.
func GetDKGPacket(id interop.Hash256, phase, index int) []byte {
	s := GetDKG()
	if s.Phase == 0 || !s.ID.Equals(id) || phase < dkgKeys || phase > dkgResponses || index < 0 || index >= len(s.Members) {
		panic("invalid DKG packet slot")
	}
	packet := storage.LocalGet(dkgPacketKey(phase, index))
	if packet == nil {
		panic("DKG packet not found")
	}
	return packet
}

// GetActiveCommittee returns the public key material after unanimous confirmation.
func GetActiveCommittee() ActiveCommittee {
	if GetDKG().Phase != dkgActive {
		panic("committee not active")
	}
	descriptor := storage.LocalGet([]byte{descriptorKey})
	return ActiveCommittee{Descriptor: descriptor, Commitment: crypto.Sha256(descriptor)}
}

func dkgPacketKey(phase, index int) []byte {
	key := append([]byte{dkgPacketPrefix}, byte(phase))
	return append(key, byte(index))
}

func clearDKGPackets() {
	it := storage.LocalFind([]byte{dkgPacketPrefix}, storage.KeysOnly)
	for iterator.Next(it) {
		storage.LocalDelete(iterator.Value(it).([]byte))
	}
}
