package domain

const MinLogRetentionBytes int64 = 1 << 30

// LogRetention counts persisted UTF-8 job/build tails (including each exposed
// copy) and the encoded node system-event history. Zero limit means unlimited.
type LogRetention struct {
	LimitBytes int64 `json:"limitBytes"`
	UsedBytes  int64 `json:"usedBytes"`
}

func (j Job) RetainedLogBytes() int64 {
	n := int64(len(j.StdoutTail)) + int64(len(j.StderrTail))
	if j.Allocation != nil {
		for _, m := range j.Allocation.Members {
			n += int64(len(m.StdoutTail)) + int64(len(m.StderrTail))
		}
	}
	return n
}
