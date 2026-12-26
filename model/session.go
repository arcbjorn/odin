package model

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
)

// sessionSalt is new in every process, so that an id cannot be traced back to what
// a conversation began with.
var sessionSalt = func() []byte {
	salt := make([]byte, 32)
	// It does not return an error: without randomness the program ends.
	_, _ = rand.Read(salt)
	return salt
}()

// SessionID returns an id for the conversation that messages belong to: the same for
// every request of it, and another one for every other conversation. A conversation is
// known by its first message, which stays while it grows.
func SessionID(messages []Message) string {
	if len(messages) == 0 {
		return ""
	}
	hash := sha256.New()
	hash.Write(sessionSalt)
	hash.Write([]byte(messages[0].Role + "\x00" + messages[0].Content))
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

// sessionOf is the id to send with a request. One that was made without the agent
// loop, such as a check of a provider, is a conversation of its own.
func sessionOf(req Request) string {
	if req.SessionID != "" {
		return req.SessionID
	}
	return SessionID(req.Messages)
}
