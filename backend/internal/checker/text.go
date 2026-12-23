package checker

import "strings"

// maxRemoteText bounds one remote-supplied string, in bytes. A TXT
// character-string (255) and the longest escaped DNS name (about 1,000) fit.
const maxRemoteText = 1024

// sanitizeText strips C0 control bytes and DEL from remote-supplied text and
// clips it to maxRemoteText.
// A NUL byte survives json.Marshal as a six-byte Unicode escape, which jsonb
// rejects (SQLSTATE 22P05); one such byte anywhere in a Detail fails the whole
// commit batch and the domain's scan is lost. Every string built from bytes a
// remote host chose passes through here first.
func sanitizeText(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(s) > maxRemoteText {
		s = strings.ToValidUTF8(s[:maxRemoteText], "") // drops a rune cut in half
	}
	return s
}

// sanitizeTexts returns a cleaned copy. Callers pass slices owned by parsed
// certificates and DNS messages, so cleaning in place is not an option.
func sanitizeTexts(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = sanitizeText(s)
	}
	return out
}
