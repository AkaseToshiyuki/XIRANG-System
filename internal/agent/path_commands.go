package agent

import (
	"errors"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
)

// Keep deferred runs and their cancellations ordered. Interactive stop handles
// an unstarted reservation by writing a durable tombstone, so it can run immediately.
type pathCommandQueue struct{ pending []*xirangv1.ControlMessage }

func startsWork(message *xirangv1.ControlMessage) bool {
	return message.GetRunAssignment() != nil || message.GetRunNativeBuild() != nil || message.GetOpenTerminal() != nil || message.GetStartInteractive() != nil || message.GetGrantInteractive() != nil || message.GetResizeInteractive() != nil
}

func (queue *pathCommandQueue) dispatch(message *xirangv1.ControlMessage, changing bool, apply func(*xirangv1.ControlMessage) error) error {
	if message.GetStopInteractive() != nil || len(queue.pending) == 0 && !(changing && startsWork(message)) {
		return apply(message)
	}
	if len(queue.pending) >= 128 {
		return errors.New("pending shared path command limit reached")
	}
	queue.pending = append(queue.pending, message)
	return nil
}

func (queue *pathCommandQueue) drain(changing func() bool, apply func(*xirangv1.ControlMessage) error) error {
	for len(queue.pending) > 0 {
		// A completed-operation replay can arrive while another mount runs.
		// A queued command may also start the next path change.
		if changing() {
			return nil
		}
		if err := apply(queue.pending[0]); err != nil {
			return err
		}
		queue.pending = queue.pending[1:]
	}
	return nil
}
