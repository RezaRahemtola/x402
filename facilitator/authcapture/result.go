package authcapture

import (
	"regexp"
	"strconv"
	"strings"
)

// Outcome is what an escrow realm's Authorize answered.
type Outcome int

const (
	// OutcomeUnrecognized: the answer is outside the escrow surface.
	OutcomeUnrecognized Outcome = iota
	// OutcomeHeld: "ok:<holdId>", the hold is placed.
	OutcomeHeld
	// OutcomeNeedsApproval: "needs_approval:<task>", the request awaits the
	// approver and no hold is placed.
	OutcomeNeedsApproval
	// OutcomeAlreadySettled: "already_settled", the payment id names a hold.
	OutcomeAlreadySettled
	// OutcomeRefused: any other reason code.
	OutcomeRefused
)

// reasonCode is the shape of a refusal an escrow realm answers with.
var reasonCode = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// ParseResult reads a delivered or simulated Authorize call's data: gno renders
// the one string it returned as ("<quoted>" string), followed by a blank line.
// It returns the outcome and the hold id, the approval task or the refusal's
// reason code that came with it. Anything else is OutcomeUnrecognized.
func ParseResult(data []byte) (Outcome, string) {
	s := strings.TrimRight(string(data), "\n")
	const open, closing = "(", " string)"
	if !strings.HasPrefix(s, open) || !strings.HasSuffix(s, closing) {
		return OutcomeUnrecognized, ""
	}
	v, err := strconv.Unquote(s[len(open) : len(s)-len(closing)])
	if err != nil {
		return OutcomeUnrecognized, ""
	}
	if hold, ok := strings.CutPrefix(v, "ok:"); ok {
		if hold == "" {
			return OutcomeUnrecognized, ""
		}
		return OutcomeHeld, hold
	}
	if task, ok := strings.CutPrefix(v, "needs_approval:"); ok {
		if task == "" {
			return OutcomeUnrecognized, ""
		}
		return OutcomeNeedsApproval, task
	}
	if v == "already_settled" {
		return OutcomeAlreadySettled, ""
	}
	if reasonCode.MatchString(v) {
		return OutcomeRefused, v
	}
	return OutcomeUnrecognized, ""
}
