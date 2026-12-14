package interact

import "errors"

var (
	errInvalidBizType = errors.New("unsupported business type")
	errInvalidItemID  = errors.New("item id must be a positive integer")
	errInvalidAction  = errors.New("action must be 0 or 1")
)
