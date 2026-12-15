package ens

import "time"

// maxRetries is the maximum number of attempts we do before giving up
const maxRetries uint64 = 11

// maxNameLength is the longest ENS name accepted for verification.
const maxNameLength = 255

// maxNamesPerBatch and maxConcurrentLookups bound the RPC load of one verification
// round, however many names other users claim.
const (
	maxNamesPerBatch     = 10
	maxConcurrentLookups = 3
)

// ENSBackoffTimeSec is the step of the exponential backoff
// we retry roughly for 17 hours after receiving the message 2^11 * 30
const ENSBackoffTimeSec uint64 = 30

// negativeAnswerRetries is how many times a name the chain reports as not linked
// to the key is looked up again, negativeAnswerRetryAfter apart, before it fails
// for good.
const (
	negativeAnswerRetries    uint64 = 2
	negativeAnswerRetryAfter        = 10 * time.Minute
)

// recheckFinalAfter is how long a name that failed verification for good waits
// before claiming it again gets it verified again.
const recheckFinalAfter = 24 * time.Hour
