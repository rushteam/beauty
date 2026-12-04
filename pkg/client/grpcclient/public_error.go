package grpcclient

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// PublicMessages 是 PublicError 对各类下游故障使用的对外文案,空字段使用默认文案。
type PublicMessages struct {
	// Unavailable 用于 DeadlineExceeded、Unavailable、Canceled:下游暂时不可用。
	// 写操作建议提示调用方先查询结果再决定是否重试。
	Unavailable string
	// Unimplemented 用于下游尚未部署该接口。
	Unimplemented string
	// Internal 用于其它所有错误。
	Internal string
}

// PublicError 把下游 gRPC 错误转换成可以直接展示给最终调用方(用户、Agent、MCP 工具结果)的错误:
//   - InvalidArgument、NotFound、PermissionDenied、FailedPrecondition、AlreadyExists 是下游
//     有意返回的业务错误,原样透传其消息;
//   - 其余状态码替换为 msgs 中的通用文案,避免泄露内部地址、SQL、堆栈等细节。
//
// 返回的 error 可用 errors.Unwrap / errors.Is 取回原始错误供日志使用。err 为 nil 时返回 nil。
func PublicError(err error, msgs PublicMessages) error {
	if err == nil {
		return nil
	}
	st := status.Convert(err)
	var message string
	switch st.Code() {
	case codes.InvalidArgument, codes.NotFound, codes.PermissionDenied, codes.FailedPrecondition, codes.AlreadyExists:
		message = st.Message()
	case codes.DeadlineExceeded, codes.Unavailable, codes.Canceled:
		message = orDefault(msgs.Unavailable, "service is temporarily unavailable")
	case codes.Unimplemented:
		message = orDefault(msgs.Unimplemented, "service does not support this operation yet")
	default:
		message = orDefault(msgs.Internal, "service could not complete the request")
	}
	return &publicError{message: message, cause: err}
}

type publicError struct {
	message string
	cause   error
}

func (e *publicError) Error() string { return e.message }
func (e *publicError) Unwrap() error { return e.cause }

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
