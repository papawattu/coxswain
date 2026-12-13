package controller

// jobTTLSecondsAfterFinished is set on every Job the operator builds (verify,
// clone, deliver, judge, memory-writer): Kubernetes deletes a finished Job and
// its pods 24h after it ends (T-79). An ensure step therefore must not read
// "Job not found" as "never ran" once it has recorded the Job's outcome.
const jobTTLSecondsAfterFinished int32 = 24 * 60 * 60

func jobTTL() *int32 {
	ttl := jobTTLSecondsAfterFinished
	return &ttl
}
