package aci

import (
	"crypto/ecdh"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

// Service is the TEE side of E2EE v2 and v2.1, for tests that stand in for a
// real gateway: it opens a sealed chat request and seals the answer. It checks
// a request the way spec/e2ee-v2.md §7 and §10.7 order it, except for the
// clock and replays, which a test has no use for.
type Service struct {
	Key *ecdh.PrivateKey
	// V2Only is a gateway that predates E2EE v2.1 and refuses it.
	V2Only bool
}

// ServiceError is a refusal, named by its type in spec/e2ee-v2.md §9.
type ServiceError string

func (e ServiceError) Error() string { return string(e) }

// Open checks the sealed chat request raw, sent with the headers h, and
// returns its session and its body with every sealed field restored.
func (sv Service) Open(h map[string]string, raw []byte) (*Session, map[string]any, error) {
	for _, k := range HeaderNames {
		if h[k] == "" {
			return nil, nil, ServiceError("e2ee_header_missing")
		}
	}
	v21 := false
	switch h["X-E2EE-Version"] {
	case "2":
		if h[HeaderRequestKey] != "" {
			return nil, nil, ServiceError("e2ee_invalid_version")
		}
	case "2.1":
		if sv.V2Only {
			return nil, nil, ServiceError("e2ee_invalid_version")
		}
		if h[HeaderRequestKey] == "" {
			return nil, nil, ServiceError("e2ee_header_missing")
		}
		v21 = true
	default:
		return nil, nil, ServiceError("e2ee_invalid_version")
	}
	if !ValidHeaderValue("X-E2EE-Nonce", h["X-E2EE-Nonce"]) {
		return nil, nil, ServiceError("e2ee_invalid_nonce")
	}
	ts, err := strconv.ParseInt(h["X-E2EE-Timestamp"], 10, 64)
	if err != nil {
		return nil, nil, ServiceError("e2ee_invalid_timestamp")
	}
	if strings.ToLower(trim0x(h["X-Model-Pub-Key"])) != hex.EncodeToString(sv.Key.PublicKey().Bytes()) {
		return nil, nil, ServiceError("e2ee_model_key_mismatch")
	}
	cb, err := hex.DecodeString(trim0x(h["X-Client-Pub-Key"]))
	if err != nil {
		return nil, nil, ServiceError("e2ee_invalid_public_key")
	}
	client, err := ecdh.X25519().NewPublicKey(cb)
	if err != nil {
		return nil, nil, ServiceError("e2ee_invalid_public_key")
	}
	body, err := decode(raw, true)
	if err != nil {
		return nil, nil, ServiceError("e2ee_decryption_failed")
	}
	model, ok := body["model"].(string)
	if !ok {
		return nil, nil, ServiceError("e2ee_invalid_payload_model")
	}
	s := &Session{model: model, nonce: h["X-E2EE-Nonce"], ts: ts, peer: client, keyHex: h["X-Model-Pub-Key"]}
	s.stream, _ = body["stream"].(bool)
	if !v21 {
		return s, body, sv.openV2(s, body)
	}

	// The request key: the secret, and the digest of this very body.
	s.v21 = true // for the request key's AAD, which names the v2.1 algo
	key, err := openWith(sv.Key, nil, infoReqKey, h[HeaderRequestKey], s.requestKeyAAD())
	if err != nil || len(key) != 64 {
		return nil, nil, ServiceError("e2ee_decryption_failed")
	}
	jcs, err := canonical(body)
	if err != nil || safeNumbers(body) != nil {
		return nil, nil, ServiceError("e2ee_body_mismatch")
	}
	digest := sha256.Sum256(jcs)
	if subtle.ConstantTimeCompare(digest[:], key[32:]) != 1 {
		return nil, nil, ServiceError("e2ee_body_mismatch")
	}
	if err := s.useSecret(key[:32]); err != nil {
		return nil, nil, err
	}
	locs, err := requestLocations(body)
	if err != nil {
		return nil, nil, ServiceError("e2ee_decryption_failed")
	}
	opened := 0
	for _, l := range locs {
		ct, ok := l.holder[l.key].(string)
		if !ok {
			continue
		}
		plain, err := openWith(sv.Key, s.secret, infoField, ct, s.fieldAAD(false, "", l.path))
		if err != nil {
			return nil, nil, ServiceError("e2ee_decryption_failed")
		}
		l.holder[l.key] = string(plain)
		if l.asJSON {
			// Whole content is the JSON of a string or of a list of parts.
			var v any
			if json.Unmarshal(plain, &v) != nil {
				return nil, nil, ServiceError("e2ee_decryption_failed")
			}
			switch v.(type) {
			case string, []any:
				l.holder[l.key] = v
			default:
				return nil, nil, ServiceError("e2ee_decryption_failed")
			}
		}
		opened++
	}
	if opened == 0 {
		return nil, nil, ServiceError("e2ee_decryption_failed")
	}
	return s, body, nil
}

// openV2 restores the message contents of a v2 request.
func (sv Service) openV2(s *Session, body map[string]any) error {
	msgs, _ := body["messages"].([]any)
	opened := 0
	for i, m := range msgs {
		msg, _ := m.(map[string]any)
		ct, ok := msg["content"].(string)
		if !ok {
			continue
		}
		plain, err := openWith(sv.Key, nil, infoV2, ct, s.fieldAAD(false, "", "messages."+strconv.Itoa(i)+".content"))
		if err != nil {
			return ServiceError("e2ee_decryption_failed")
		}
		msg["content"] = string(plain)
		// A plaintext that parses as a list is structured content (spec §5).
		var parts []any
		if json.Unmarshal(plain, &parts) == nil && parts != nil {
			msg["content"] = parts
		}
		opened++
	}
	if opened == 0 {
		return ServiceError("e2ee_decryption_failed")
	}
	return nil
}

// Seal seals an answer to the request of s in place: a buffered chat
// completion, or one event of a streamed one. Under v2 that is the content and
// reasoning text. Under v2.1 it is also refusals, tool call arguments and
// logprobs, and the object then gets its MAC (spec §10.5, §10.6).
func (sv Service) Seal(s *Session, doc map[string]any) error {
	id, _ := doc["id"].(string)
	salt, info := s.fieldKDF()
	put := func(l location, plain []byte) error {
		ct, err := sealTo(s.peer, salt, info, plain, s.fieldAAD(true, id, l.path), s.fixed)
		l.holder[l.key] = ct
		return err
	}
	if !s.v21 {
		choices, _ := doc["choices"].([]any)
		for pos, c := range choices {
			ch, _ := c.(map[string]any)
			idx := pos
			if n, ok := ch["index"].(json.Number); ok {
				if v, err := n.Int64(); err == nil {
					idx = int(v)
				}
			} else if f, ok := ch["index"].(float64); ok {
				idx = int(f)
			}
			for part, fields := range choiceFields {
				turn, ok := ch[part].(map[string]any)
				if !ok {
					continue
				}
				for _, f := range fields {
					if v, ok := turn[f].(string); ok {
						if err := put(location{turn, f, "choices." + strconv.Itoa(idx) + "." + part + "." + f, false}, []byte(v)); err != nil {
							return err
						}
					}
				}
			}
		}
		return nil
	}
	locs, err := answerLocations(doc)
	if err != nil {
		return err
	}
	for _, l := range locs {
		switch v := l.holder[l.key].(type) {
		case nil:
		case string:
			if l.asJSON {
				return ServiceError("e2ee_encryption_failed") // logprobs are never a string
			}
			if v == "" && strings.HasSuffix(l.path, ".delta.content") {
				delete(l.holder, l.key) // an empty delta carries nothing (spec §5)
				continue
			}
			if err := put(l, []byte(v)); err != nil {
				return err
			}
		default:
			if !l.asJSON {
				return ServiceError("e2ee_encryption_failed")
			}
			plain, err := compact(v)
			if err != nil {
				return err
			}
			if err := put(l, plain); err != nil {
				return err
			}
		}
	}
	delete(doc, macMember)
	mac, err := s.mac(doc)
	if err != nil {
		return err
	}
	doc[macMember] = mac
	return nil
}

// SessionV2 is the v2 session anyone who saw a request's headers can build:
// the model, the nonce, the time and the client's public key are all readable.
// Tests use it to play a relay that seals an answer of its own.
func SessionV2(model string, h map[string]string) (*Session, error) {
	cb, err := hex.DecodeString(h["X-Client-Pub-Key"])
	if err != nil {
		return nil, err
	}
	cp, err := ecdh.X25519().NewPublicKey(cb)
	if err != nil {
		return nil, err
	}
	ts, err := strconv.ParseInt(h["X-E2EE-Timestamp"], 10, 64)
	if err != nil {
		return nil, err
	}
	return &Session{model: model, nonce: h["X-E2EE-Nonce"], ts: ts, peer: cp, keyHex: h["X-Model-Pub-Key"]}, nil
}

// OpenField opens one sealed request field.
func (sv Service) OpenField(s *Session, field, ct string) (string, error) {
	salt, info := s.fieldKDF()
	plain, err := openWith(sv.Key, salt, info, ct, s.fieldAAD(false, "", field))
	return string(plain), err
}

// SealField seals one answer field to the client key in s.
func (sv Service) SealField(s *Session, id, field, plain string) string {
	salt, info := s.fieldKDF()
	ct, _ := sealTo(s.peer, salt, info, []byte(plain), s.fieldAAD(true, id, field), s.fixed)
	return ct
}
