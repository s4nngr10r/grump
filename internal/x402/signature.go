package x402

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

func hashWords(words string) string {
	data, _ := hex.DecodeString(words) // All words are assembled from validated ledger values.
	return keccak(string(data))
}

func (a Authorization) digest() []byte {
	domain := hashWords(keccak("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)") +
		keccak("USD Coin") + keccak("2") + fmt.Sprintf("%064x", 8453) + wordAddress(Asset)[2:])
	value, _ := strconv.ParseInt(a.Value, 10, 64)
	after, _ := strconv.ParseInt(a.ValidAfter, 10, 64)
	before, _ := strconv.ParseInt(a.ValidBefore, 10, 64)
	message := hashWords(keccak("TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)") +
		wordAddress(a.From)[2:] + wordAddress(a.To)[2:] + fmt.Sprintf("%064x%064x%064x", value, after, before) + a.Nonce[2:])
	digest, _ := hex.DecodeString(hashWords("1901" + domain + message))
	return digest
}

func (a Authorization) Verify(signature string) bool {
	if !sigPattern.MatchString(signature) {
		return false
	}
	raw, _ := hex.DecodeString(signature[2:])
	if raw[64] != 27 && raw[64] != 28 {
		return false
	}
	var scalar secp256k1.ModNScalar
	if scalar.SetByteSlice(raw[32:64]) || scalar.IsZero() || scalar.IsOverHalfOrder() {
		return false
	}
	compact := append([]byte{raw[64]}, raw[:64]...)
	pub, _, err := ecdsa.RecoverCompact(compact, a.digest())
	return err == nil && strings.EqualFold("0x"+keccak(string(pub.SerializeUncompressed()[1:]))[24:], a.From)
}
