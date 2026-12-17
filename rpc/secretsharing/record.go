package secretsharing

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/nspcc-dev/neo-go/pkg/crypto/keys"
	"github.com/nspcc-dev/neo-go/pkg/rpcclient/unwrap"
	"github.com/nspcc-dev/neo-go/pkg/util"
)

// ThresholdRecord contains the record approved for a recipient.
type ThresholdRecord struct {
	Ciphertext []byte
	Capsule    []byte
	Committee  [32]byte
	Issuer     util.Uint160
	Group      string
}

// IsAccessDenied reports whether a record or request read failed with a known
// Secret Sharing or NNS policy exception. Transport errors and unrelated VM
// faults are not access denials.
func IsAccessDenied(err error) bool {
	fault, ok := errors.AsType[unwrap.Exception](err)
	if !ok {
		return false
	}
	msg := fault.Error()
	if _, detail, ok := strings.Cut(msg, "unhandled exception: "); ok {
		msg = strings.Trim(detail, `"`)
	}
	switch msg {
	case "recipient is not a member", "recipient key mismatch", "record not found", "record expired", "request not found",
		"unexpected domain owner", "domain has a delegated admin", "token not found", "name has expired", "parent domain has expired":
		return true
	default:
		return false
	}
}

// RecordID derives the public record ID before publishing an issuer's nonce.
func RecordID(issuer util.Uint160, nonce [16]byte) [16]byte {
	sum := sha256.Sum256(append(issuer.BytesBE(), nonce[:]...))
	return [16]byte(sum[:16])
}

// GetThresholdRecord decodes the record authorized for pub at the reader's state.
func (c *ContractReader) GetThresholdRecord(id []byte, pub *keys.PublicKey) (ThresholdRecord, error) {
	s, err := c.GetThreshold(id, pub.GetScriptHash(), pub)
	if err != nil {
		return ThresholdRecord{}, fmt.Errorf("read threshold authorization: %w", err)
	}
	if s == nil || !s.Version.IsInt64() || s.Version.Int64() != 1 {
		return ThresholdRecord{}, errors.New("unsupported threshold record version")
	}
	if len(s.Committee) != 32 {
		return ThresholdRecord{}, errors.New("invalid committee commitment")
	}
	if s.Group == "" {
		return ThresholdRecord{}, errors.New("invalid threshold group")
	}
	return ThresholdRecord{
		Ciphertext: s.Ciphertext, Capsule: s.Capsule, Committee: [32]byte(s.Committee),
		Issuer: s.Issuer, Group: s.Group,
	}, nil
}
