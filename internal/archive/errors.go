package archive

import "errors"

type Failure struct {
	Code    string
	Message string
}

func (f *Failure) Error() string        { return f.Message }
func failed(code, message string) error { return &Failure{code, message} }
func ErrorCode(err error) string {
	var f *Failure
	if errors.As(err, &f) {
		return f.Code
	}
	return "operation_failed"
}
