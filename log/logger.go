package log

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/CMSgov/bcda-app/bcda/constants"
	"github.com/CMSgov/bcda-app/conf"
	sloglogrus "github.com/samber/slog-logrus"
	"github.com/sirupsen/logrus"
)

var (
	API     logrus.FieldLogger = defaultFieldLogger("api")
	Auth    logrus.FieldLogger = defaultFieldLogger("auth")
	BFDAPI  logrus.FieldLogger = defaultFieldLogger("bfd")
	Request logrus.FieldLogger = defaultFieldLogger("request")
	SSAS    logrus.FieldLogger = defaultFieldLogger("ssas")

	Worker logrus.FieldLogger = defaultFieldLogger("worker")
	Health logrus.FieldLogger = defaultFieldLogger("health")
	mbiRex                    = regexp.MustCompile(`[1-9][a-zA-Z][a-zA-Z0-9][0-9]-?[a-zA-Z][a-zA-Z0-9][0-9]-?[a-zA-Z]{2}[0-9]{2}`)
)

// setup global access to loggers, overwrite default logger
func SetupLoggers() {
	API = newFieldLogger("api", "api")
	Auth = newFieldLogger("api", "auth")
	BFDAPI = newFieldLogger("api", "bfd")
	Request = newFieldLogger("api", "request")
	SSAS = newFieldLogger("api", "ssas")

	Worker = newFieldLogger("worker", "worker")
	Health = newFieldLogger("worker", "health")
}

// customize newFieldLogger and output to files
func newFieldLogger(application, logType string) logrus.FieldLogger {
	logger := newLogger()
	fields := defaultFields(application)
	fields["log_type"] = logType
	return logger.WithFields(fields)
}

func newLogger() *logrus.Logger {
	logger := logrus.New()
	// Disable the HTML escape so we get the raw URLs
	logger.SetFormatter(&logrus.JSONFormatter{
		DisableHTMLEscape: true,
		TimestampFormat:   time.RFC3339Nano,
	})
	hook := &SensitiveDataHook{
		Mask: "sensitive value redacted",
		Patterns: []*regexp.Regexp{
			// mbis
			mbiRex,
		},
	}

	logger.AddHook(hook)
	logger.SetReportCaller(true)
	return logger
}

// default logger, always available, outputs to stdout
func defaultFieldLogger(logType string) logrus.FieldLogger {
	logger := logrus.New()
	logger.SetFormatter(&logrus.JSONFormatter{
		DisableHTMLEscape: true,
		TimestampFormat:   time.RFC3339Nano,
	})
	hook := &SensitiveDataHook{
		Mask: "sensitive value redacted",
		Patterns: []*regexp.Regexp{
			// mbis
			mbiRex,
		},
	}

	logger.AddHook(hook)
	logger.SetReportCaller(true)
	fields := defaultFields("default")
	fields["log_type"] = logType
	return logger.WithFields(fields)
}

func defaultFields(application string) logrus.Fields {
	return logrus.Fields{
		"application": application,
		"environment": conf.GetEnv("DEPLOYMENT_TARGET"),
		"source_app":  "bcda",
		"version":     constants.Version,
	}
}

// River requires a slog.Logger for logging, this function converts logrus to slog
func NewSlogLogger(application string) *slog.Logger {
	logrusLogger := newLogger()
	handler := sloglogrus.Option{Logger: logrusLogger}.NewLogrusHandler()
	return slogLoggerFromHandler(handler, application)
}

func slogLoggerFromHandler(handler slog.Handler, application string) *slog.Logger {
	return slog.New(handler).With(
		"application", application,
		"environment", conf.GetEnv("DEPLOYMENT_TARGET"),
		"source_app", "bcda",
		"version", constants.Version,
	)
}

// type to create context.Context key
type CtxLoggerKeyType string

// context.Context key to set/get logrus.FieldLogger value within request context
const CtxLoggerKey CtxLoggerKeyType = "ctxLogger"

type StructuredLoggerEntry struct {
	Logger logrus.FieldLogger
}

func (l *StructuredLoggerEntry) Write(status int, bytes int, header http.Header, elapsed time.Duration, extra interface{}) {
	l.Logger = l.Logger.WithFields(logrus.Fields{
		"resp_status": status, "resp_bytes_length": bytes,
		"resp_elapsed_ms": float64(elapsed.Nanoseconds()) / 1000000.0,
	})

	if status >= 500 {
		l.Logger.Errorln("request complete")
	} else {
		l.Logger.Infoln("request complete")
	}
}

func (l *StructuredLoggerEntry) Panic(v interface{}, stack []byte) {
	l.Logger = l.Logger.WithFields(logrus.Fields{
		"stack": string(stack),
		"panic": fmt.Sprintf("%+v", v),
	})
}

func NewStructuredLoggerEntry(logger logrus.FieldLogger, ctx context.Context) context.Context {
	newLogEntry := &StructuredLoggerEntry{Logger: logger.WithFields(logrus.Fields{})}
	ctx = context.WithValue(ctx, CtxLoggerKey, newLogEntry)
	return ctx
}

// Gets the logrus.FieldLogger from a context
func GetCtxLogger(ctx context.Context) logrus.FieldLogger {
	entry := ctx.Value(CtxLoggerKey)
	if entry != nil {
		return entry.(*StructuredLoggerEntry).Logger
	}
	return API
}

// Appends additional fields to our logger and sets it back into context
func SetLoggerFields(ctx context.Context, fields logrus.Fields) (context.Context, logrus.FieldLogger) {
	entry := ctx.Value(CtxLoggerKey).(*StructuredLoggerEntry)
	entry.Logger = entry.Logger.WithFields(fields)
	nCtx := context.WithValue(ctx, CtxLoggerKey, entry)

	return nCtx, entry.Logger
}

// Sets fields into logger, writes error entry, and sets logger back into context
func WriteErrorWithFields(ctx context.Context, msg string, fields logrus.Fields) (context.Context, logrus.FieldLogger) {
	logger := GetCtxLogger(ctx)
	logger = logger.WithFields(fields)
	logger.Error(msg)

	nCtx := context.WithValue(ctx, CtxLoggerKey, &StructuredLoggerEntry{Logger: logger})
	return nCtx, logger
}

// Sets fields into logger, writes warning entry, and sets logger back into context
func WriteWarnWithFields(ctx context.Context, msg string, fields logrus.Fields) (context.Context, logrus.FieldLogger) {
	logger := GetCtxLogger(ctx)
	logger = logger.WithFields(fields)
	logger.Warn(msg)

	nCtx := context.WithValue(ctx, CtxLoggerKey, &StructuredLoggerEntry{Logger: logger})
	return nCtx, logger
}

// Sets fields into logger, writes info entry, and sets logger back into context
func WriteInfoWithFields(ctx context.Context, msg string, fields logrus.Fields) (context.Context, logrus.FieldLogger) {
	logger := GetCtxLogger(ctx)
	logger = logger.WithFields(fields)
	logger.Info(msg)

	nCtx := context.WithValue(ctx, CtxLoggerKey, &StructuredLoggerEntry{Logger: logger})
	return nCtx, logger
}

// Used for sanitizing sensitive values; additional regex can be added in the logger setup above
type SensitiveDataHook struct {
	Patterns []*regexp.Regexp
	Mask     string
}

func (h *SensitiveDataHook) Levels() []logrus.Level {
	return logrus.AllLevels
}

func (h *SensitiveDataHook) Fire(entry *logrus.Entry) error {
	for key, val := range entry.Data {
		entry.Data[key] = h.sanitizeValue(val)
	}
	entry.Message = h.sanitizeString(entry.Message)

	return nil
}

func (h *SensitiveDataHook) sanitizeValue(val interface{}) interface{} {
	switch v := val.(type) {
	case string:
		c := v
		return h.sanitizeString(c)
	case fmt.Stringer:
		s := v.String()
		sanitized := h.sanitizeString(s)
		if sanitized != s {
			return sanitized
		}
		return val
	case map[string]interface{}:
		if v == nil {
			return v
		}
		sanitized := make(map[string]interface{}, len(v))
		for k, subVal := range v {
			sanitized[k] = h.sanitizeValue(subVal)
		}
		return sanitized
	case []string:
		if v == nil {
			return v
		}
		sanitized := make([]string, len(v))
		for i, s := range v {
			sanitized[i] = h.sanitizeString(s)
		}
		return sanitized
	case error:
		s := v.Error()
		sanitized := h.sanitizeString(s)
		if sanitized != s {
			return sanitized
		}
		return val
	default:
		return val
	}
}

func (h *SensitiveDataHook) sanitizeString(s string) string {
	for _, re := range h.Patterns {
		s = re.ReplaceAllString(s, h.Mask)
	}
	return s
}
