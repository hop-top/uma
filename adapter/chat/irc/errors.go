package irc

import "hop.top/uma/model"

// final is a definite error no retry can change.
func final(code model.ErrorCode, msg string) *model.Error {
	return &model.Error{Code: code, SafeMessage: msg, Retry: model.NoRetry}
}
