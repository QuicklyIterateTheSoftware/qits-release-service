package signingkeys

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"unicode/utf16"
)

// go-pkcs12 names no key: its Encoder sets a key bag's localKeyId and no
// friendlyName, and Java's PKCS12KeyStore (keytool, apksigner) then calls the
// key "1". nameKey adds the friendlyName attribute to the key bag of a
// keystore go-pkcs12's Modern encoder wrote, and computes its MAC anew. The
// key bag sits in the keystore's plain SafeContents (the key itself is
// shrouded inside it), so nothing is decrypted: only the attribute is added
// and the HMAC-SHA-256 recomputed (RFC 7292, appendix B, for its key).

var (
	oidData               = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidShroudedKeyBag     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 2}
	oidFriendlyName       = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 20}
	oidSHA256             = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
	errUnexpectedKeystore = errors.New("signingkeys: the keystore is not as go-pkcs12's Modern encoder writes it")
)

// The PKCS#12 structures, as go-pkcs12 declares them.
type (
	pfxPdu struct {
		Version  int
		AuthSafe contentInfo
		MacData  macData `asn1:"optional"`
	}
	contentInfo struct {
		ContentType asn1.ObjectIdentifier
		Content     asn1.RawValue `asn1:"tag:0,explicit,optional"`
	}
	macData struct {
		Mac        digestInfo
		MacSalt    []byte
		Iterations int `asn1:"optional,default:1"`
	}
	digestInfo struct {
		Algorithm pkix.AlgorithmIdentifier
		Digest    []byte
	}
	safeBag struct {
		ID         asn1.ObjectIdentifier
		Value      asn1.RawValue     `asn1:"tag:0,explicit"`
		Attributes []pkcs12Attribute `asn1:"set,optional"`
	}
	pkcs12Attribute struct {
		ID    asn1.ObjectIdentifier
		Value asn1.RawValue `asn1:"set"`
	}
)

// nameKey returns pfx with its one key bag named name.
func nameKey(pfx []byte, password, name string) ([]byte, error) {
	var p pfxPdu
	if err := unmarshal(pfx, &p); err != nil {
		return nil, err
	}
	if !p.AuthSafe.ContentType.Equal(oidData) || !p.MacData.Mac.Algorithm.Algorithm.Equal(oidSHA256) {
		return nil, errUnexpectedKeystore
	}
	var safeBytes []byte
	if err := unmarshal(p.AuthSafe.Content.Bytes, &safeBytes); err != nil {
		return nil, err
	}
	var safe []contentInfo
	if err := unmarshal(safeBytes, &safe); err != nil {
		return nil, err
	}
	named := 0
	for i, ci := range safe {
		if !ci.ContentType.Equal(oidData) {
			continue
		}
		var contents []byte
		if err := unmarshal(ci.Content.Bytes, &contents); err != nil {
			return nil, err
		}
		var bags []safeBag
		if err := unmarshal(contents, &bags); err != nil {
			return nil, err
		}
		for j := range bags {
			if !bags[j].ID.Equal(oidShroudedKeyBag) {
				continue
			}
			attr, err := friendlyName(name)
			if err != nil {
				return nil, err
			}
			bags[j].Attributes = append(bags[j].Attributes, attr)
			named++
		}
		renamed, err := asn1.Marshal(bags)
		if err != nil {
			return nil, err
		}
		if safe[i].Content, err = explicitOctets(renamed); err != nil {
			return nil, err
		}
	}
	if named != 1 {
		return nil, errUnexpectedKeystore
	}
	safeBytes, err := asn1.Marshal(safe)
	if err != nil {
		return nil, err
	}
	if p.AuthSafe.Content, err = explicitOctets(safeBytes); err != nil {
		return nil, err
	}
	iterations := p.MacData.Iterations
	if iterations < 1 {
		iterations = 1
	}
	mac := hmac.New(sha256.New, pkcs12KDF(bmpPassword(password), p.MacData.MacSalt, 3, iterations, sha256.Size))
	mac.Write(safeBytes)
	p.MacData.Mac.Digest = mac.Sum(nil)
	return asn1.Marshal(p)
}

func unmarshal(in []byte, out any) error {
	rest, err := asn1.Unmarshal(in, out)
	if err == nil && len(rest) != 0 {
		err = errUnexpectedKeystore
	}
	if err != nil {
		return fmt.Errorf("signingkeys: reading the keystore: %w", err)
	}
	return nil
}

// explicitOctets is content's [0] EXPLICIT OCTET STRING, as a ContentInfo
// carries data.
func explicitOctets(content []byte) (asn1.RawValue, error) {
	octets, err := asn1.Marshal(content)
	if err != nil {
		return asn1.RawValue{}, err
	}
	return asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: octets}, nil
}

// friendlyName is the PKCS#9 friendlyName attribute: a SET of one
// BMPString.
func friendlyName(name string) (pkcs12Attribute, error) {
	bmp, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagBMPString, Bytes: utf16BE(name)})
	if err != nil {
		return pkcs12Attribute{}, err
	}
	return pkcs12Attribute{ID: oidFriendlyName,
		Value: asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSet, IsCompound: true, Bytes: bmp}}, nil
}

func utf16BE(s string) []byte {
	var out []byte
	for _, r := range utf16.Encode([]rune(s)) {
		out = append(out, byte(r>>8), byte(r))
	}
	return out
}

// bmpPassword is the password as PKCS#12's MAC key derivation takes it: a
// BMPString with a terminating zero.
func bmpPassword(password string) []byte {
	return append(utf16BE(password), 0, 0)
}

// pkcs12KDF is RFC 7292's key derivation (appendix B.2) with SHA-256: size
// bytes of key material of purpose id (3: the MAC key).
func pkcs12KDF(password, salt []byte, id byte, iterations, size int) []byte {
	const v = 64
	fill := func(b []byte) []byte {
		if len(b) == 0 {
			return nil
		}
		out := make([]byte, v*((len(b)+v-1)/v))
		for i := range out {
			out[i] = b[i%len(b)]
		}
		return out
	}
	d := bytes.Repeat([]byte{id}, v)
	in := append(fill(salt), fill(password)...)
	var out []byte
	for len(out) < size {
		h := sha256.New()
		h.Write(d)
		h.Write(in)
		a := h.Sum(nil)
		for range iterations - 1 {
			s := sha256.Sum256(a)
			a = s[:]
		}
		out = append(out, a...)
		if len(out) >= size {
			break
		}
		b := fill(a)
		for k := 0; k < len(in); k += v {
			carry := 1
			for x := v - 1; x >= 0; x-- {
				s := int(in[k+x]) + int(b[x]) + carry
				in[k+x], carry = byte(s), s>>8
			}
		}
	}
	return out[:size]
}
