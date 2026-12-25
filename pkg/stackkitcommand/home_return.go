package stackkitcommand

import "regexp"

// How the Guard settles an update of the home that was cut off after its way
// back had begun: the word, the lifecycle operation, the release the home
// returned to and what is proven about the data or, after the last attempt, the
// reason why it did not arrive.
const (
	homeUpdateReturned    = "home_update_returned"
	homeUpdateNotReturned = "home_update_not_returned"
	homeUpdateWithData    = "data_restored"
	homeUpdateDataUnknown = "data_not_confirmed"
)

// How the Guard settles a repair or a change set of the home that was cut off
// after its way back had begun. The data stayed as it was.
const (
	HomeChangeReturned    = "home_change_returned"
	HomeChangeNotReturned = "home_change_not_returned"
)

// StaleOperationsDigestRefusalMessage is the Guard's pre-change refusal when an
// older StackKits CLI cannot safely run an upgrade after Guard self-updated.
// StaleOperationsDigestRefusalPrefix is kept stable so already-released Guards
// are recognized consistently.
const (
	StaleOperationsDigestRefusalPrefix  = "the server's StackKits command is too old for this update, because the Homelab Guard on the server was updated since the last one"
	StaleOperationsDigestRefusalMessage = StaleOperationsDigestRefusalPrefix + "; nothing was changed. Homelab installs a newer command with a later StackKits release; start the update again then"
)

// HomeUpdateReturn is that settlement.
type HomeUpdateReturn struct {
	OperationID, PriorRelease string
	// Returned: the previous state runs and passed its checks.
	Returned bool
	// DataRestored: the server put the data from before the update back and
	// compared it.
	DataRestored bool
	// Failure is the closed reason why the home did not arrive.
	Failure string
}

const homeUpdateUnnamed = "return_did_not_finish"

var homeUpdateReason = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

var homeUpdateReturnPattern = regexp.MustCompile(`\b(home_update_(?:not_)?returned) (upgrade-[0-9a-f]+-[0-9a-f]+) (v?[0-9]+\.[0-9]+\.[0-9]+) ([A-Za-z0-9][A-Za-z0-9._-]{0,127})$`)

// String is the reason in the Guard's result revision.
func (r HomeUpdateReturn) String() string {
	word, end := homeUpdateReturned, homeUpdateDataUnknown
	switch {
	case !r.Returned:
		word, end = homeUpdateNotReturned, r.Failure
		if !homeUpdateReason.MatchString(end) {
			end = homeUpdateUnnamed
		}
	case r.DataRestored:
		end = homeUpdateWithData
	}
	return word + " " + r.OperationID + " " + r.PriorRelease + " " + end
}

// ParseHomeUpdateReturn reads the settlement at the end of a command's error.
func ParseHomeUpdateReturn(text string) (HomeUpdateReturn, bool) {
	match := homeUpdateReturnPattern.FindStringSubmatch(text)
	if match == nil {
		return HomeUpdateReturn{}, false
	}
	result := HomeUpdateReturn{OperationID: match[2], PriorRelease: match[3], Returned: match[1] == homeUpdateReturned}
	switch {
	case !result.Returned:
		result.Failure = match[4]
	case match[4] == homeUpdateWithData:
		result.DataRestored = true
	case match[4] != homeUpdateDataUnknown:
		return HomeUpdateReturn{}, false
	}
	return result, true
}
