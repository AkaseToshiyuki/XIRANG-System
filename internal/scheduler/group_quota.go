package scheduler

import "fmt"

// Total is the requested reservation plus other reservations held by its owner.
type GroupQuotaError struct {
	Field string `json:"field"`
	Limit int64  `json:"limit"`
	Total int64  `json:"total"`
}

func (e *GroupQuotaError) Error() string {
	return fmt.Sprintf("user group quota exceeded for %s (total %d, limit %d)", e.Field, e.Total, e.Limit)
}
func (e *GroupQuotaError) Unwrap() error { return ErrQuotaExceeded }
