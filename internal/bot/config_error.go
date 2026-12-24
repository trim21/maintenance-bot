package bot

import "fmt"

type ConfigErrorKind int

const (
	ConfigErrorNotFound ConfigErrorKind = iota
	ConfigErrorInvalid
)

type ConfigError struct {
	kind ConfigErrorKind
	msg  string
}

func (e *ConfigError) Error() string { return e.msg }

func configNotFoundError() *ConfigError {
	return &ConfigError{kind: ConfigErrorNotFound, msg: "maintenance-bot config not found"}
}

func configInvalidError(format string, args ...any) *ConfigError {
	return &ConfigError{
		kind: ConfigErrorInvalid,
		msg:  "invalid maintenance-bot config: " + fmt.Sprintf(format, args...),
	}
}
