package specconst

import (
	"errors"
	"fmt"
)

// CodedError 是层间传递的具名错误：已登记六位码、可安全展示的描述与可诊断原因链。
// Error() 只给码与安全文案，不透传上游错误原文、凭据或栈信息。
type CodedError struct {
	Code    int
	Message string
	Cause   error
}

func (e *CodedError) Error() string {
	return fmt.Sprintf("%d: %s", e.Code, e.Message)
}

// Unwrap 保留原因链，供 errors.Is／errors.As 诊断与哨兵判定使用。
func (e *CodedError) Unwrap() error { return e.Cause }

// Fail 构造层间具名错误；message 必须可安全展示，cause 只用于诊断。
func Fail(code int, message string, cause error) error {
	return &CodedError{Code: code, Message: message, Cause: cause}
}

// CodeOf 提取层间错误携带的码与安全描述；无码错误返回 ok=false 与收敛值。
func CodeOf(err error) (int, string, bool) {
	var coded *CodedError
	if errors.As(err, &coded) && coded != nil {
		return coded.Code, coded.Message, true
	}
	return CodeDatabase, "内部依赖不可用", false
}
