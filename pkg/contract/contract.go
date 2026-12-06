// Package contract holds the job contract shared by tret's built-in workers,
// the examples, and third-party workers: strict decoding of job input and the
// failure taxonomy a worker reports with.
//
// The taxonomy follows the engine's WorkerError semantics: a Failure carries an
// error code and zero scheduled retries — it is a catchable BPMN error, and a
// process without a matching error boundary gets an incident. A Transient
// carries no code: the engine spends one of the job's retries and hands the job
// out again after the backoff of the task definition.
package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	"github.com/pbinitiative/zenbpm/pkg/zenclient"
)

// DecodeStrict decodes exactly one JSON value from raw into into, rejecting
// unknown object fields and trailing data.
func DecodeStrict(raw []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

// Failure reports a permanent failure: a catchable BPMN error with the given
// code and zero scheduled retries.
func Failure(code string, err error) (map[string]any, *zenclient.WorkerError) {
	zero := int32(0)
	return nil, &zenclient.WorkerError{Err: err, ErrorCode: code, Retries: &zero}
}

// Transient reports a failure which another attempt may survive: no error code,
// so the engine spends one of the job's retries instead of raising a BPMN
// error.
func Transient(err error) (map[string]any, *zenclient.WorkerError) {
	return nil, &zenclient.WorkerError{Err: err}
}
