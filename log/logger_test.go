package log

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/CMSgov/bcda-app/bcda/constants"
	"github.com/CMSgov/bcda-app/bcda/testUtils"
	"github.com/CMSgov/bcda-app/conf"
	"github.com/pborman/uuid"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// this is a synth MBI
var m = "1SY2C00AA00"

func TestLoggers_ToSTDOut(t *testing.T) {
	env := uuid.New()
	conf.SetEnv(t, "DEPLOYMENT_TARGET", env)
	tests := []struct {
		logType string
		// Use a supplier since the logger's reference will be updated everytime we call
		// setup func. This allows us to retrieve the refreshed logger
		logSupplier func() logrus.FieldLogger
	}{
		{"api", func() logrus.FieldLogger { return API }},
		{"auth", func() logrus.FieldLogger { return Auth }},
		{"bfd", func() logrus.FieldLogger { return BFDAPI }},
		{"request", func() logrus.FieldLogger { return Request }},
		{"ssas", func() logrus.FieldLogger { return SSAS }},

		{"worker", func() logrus.FieldLogger { return Worker }},
		{"health", func() logrus.FieldLogger { return Health }},
	}
	for _, tt := range tests {
		t.Run(tt.logType, func(t *testing.T) {
			// Refresh the logger to reference the new configs
			SetupLoggers()

			testLogger := test.NewLocal(testUtils.GetLogger(tt.logSupplier()))

			msg := uuid.New()
			tt.logSupplier().Info(msg)

			assert.Equal(t, 1, len(testLogger.Entries))
			assert.Equal(t, msg, testLogger.LastEntry().Message)
			assert.Equal(t, tt.logType, testLogger.LastEntry().Data["log_type"])
			assert.Equal(t, "bcda", testLogger.LastEntry().Data["source_app"])
			testLogger.Reset()
		})
	}
}

func TestDefaultLogger(t *testing.T) {
	API := defaultFieldLogger("test-log-type")
	testLogger := test.NewLocal(testUtils.GetLogger(API))

	msg := uuid.New()
	API.Info(msg)

	assert.Equal(t, 1, len(testLogger.Entries))
	assert.Equal(t, msg, testLogger.LastEntry().Message)
	assert.Equal(t, "default", testLogger.LastEntry().Data["application"])
	assert.Equal(t, conf.GetEnv("DEPLOYMENT_TARGET"), testLogger.LastEntry().Data["environment"])
	assert.Equal(t, "test-log-type", testLogger.LastEntry().Data["log_type"])
	assert.Equal(t, constants.Version, testLogger.LastEntry().Data["version"])
}

func TestSetLoggerFields(t *testing.T) {
	apiLogger := defaultFieldLogger("test-log-type")
	testLogger := test.NewLocal(testUtils.GetLogger(apiLogger))
	newLogEntry := &StructuredLoggerEntry{Logger: apiLogger}
	ctx := context.WithValue(context.Background(), CtxLoggerKey, newLogEntry)
	_, logger := SetLoggerFields(ctx, logrus.Fields{"request_id": "123456", "cms_id": "A0000"})

	logger.WithField("test", "entry").Error("test-msg")
	entry := testLogger.LastEntry()

	assert.Equal(t, "test-msg", entry.Message)
	assert.Equal(t, "123456", entry.Data["request_id"])
	assert.Equal(t, "A0000", entry.Data["cms_id"])
	assert.Equal(t, "entry", entry.Data["test"])
}

func TestWriteErrorWithFields(t *testing.T) {
	apiLogger := defaultFieldLogger("test-log-type")
	testLogger := test.NewLocal(testUtils.GetLogger(apiLogger))
	newLogEntry := &StructuredLoggerEntry{Logger: apiLogger}
	ctx := context.WithValue(context.Background(), CtxLoggerKey, newLogEntry)

	resultCtx, resultLogger := WriteErrorWithFields(ctx, "test-msg", logrus.Fields{"key1": "val1", "key2": "val2"})
	entry := testLogger.LastEntry()

	assert.Equal(t, "test-msg", entry.Message)
	assert.Equal(t, "val1", entry.Data["key1"])
	assert.Equal(t, "val2", entry.Data["key2"])
	assert.Equal(t, logrus.ErrorLevel, entry.Level)

	// verify logger retains fields
	resultLogger.Error("new-test")
	entry = testLogger.LastEntry()

	assert.Equal(t, "new-test", entry.Message)
	assert.Equal(t, "val1", entry.Data["key1"])

	// verify logger set in ctx retains fields
	verifyLogger := GetCtxLogger(resultCtx)
	verifyLogger.Error("newest-test")
	entry = testLogger.LastEntry()

	assert.Equal(t, "newest-test", entry.Message)
	assert.Equal(t, "val1", entry.Data["key1"])
}

func TestWriteWarnWithFields(t *testing.T) {
	apiLogger := defaultFieldLogger("test-log-type")
	testLogger := test.NewLocal(testUtils.GetLogger(apiLogger))
	newLogEntry := &StructuredLoggerEntry{Logger: apiLogger}
	ctx := context.WithValue(context.Background(), CtxLoggerKey, newLogEntry)

	resultCtx, resultLogger := WriteWarnWithFields(ctx, "test-msg", logrus.Fields{"key1": "val1", "key2": "val2"})
	entry := testLogger.LastEntry()

	assert.Equal(t, "test-msg", entry.Message)
	assert.Equal(t, "val1", entry.Data["key1"])
	assert.Equal(t, "val2", entry.Data["key2"])
	assert.Equal(t, logrus.WarnLevel, entry.Level)

	// verify logger retains fields
	resultLogger.Error("new-test")
	entry = testLogger.LastEntry()

	assert.Equal(t, "new-test", entry.Message)
	assert.Equal(t, "val1", entry.Data["key1"])

	// verify logger set in ctx retains fields
	verifyLogger := GetCtxLogger(resultCtx)
	verifyLogger.Error("newest-test")
	entry = testLogger.LastEntry()

	assert.Equal(t, "newest-test", entry.Message)
	assert.Equal(t, "val1", entry.Data["key1"])
}

func TestWriteInfoWithFields(t *testing.T) {
	apiLogger := defaultFieldLogger("test-log-type")
	testLogger := test.NewLocal(testUtils.GetLogger(apiLogger))
	newLogEntry := &StructuredLoggerEntry{Logger: apiLogger}
	ctx := context.WithValue(context.Background(), CtxLoggerKey, newLogEntry)

	resultCtx, resultLogger := WriteInfoWithFields(ctx, "test-msg", logrus.Fields{"key1": "val1", "key2": "val2"})
	entry := testLogger.LastEntry()

	assert.Equal(t, "test-msg", entry.Message)
	assert.Equal(t, "val1", entry.Data["key1"])
	assert.Equal(t, "val2", entry.Data["key2"])
	assert.Equal(t, logrus.InfoLevel, entry.Level)

	// verify logger retains fields
	resultLogger.Error("new-test")
	entry = testLogger.LastEntry()

	assert.Equal(t, "new-test", entry.Message)
	assert.Equal(t, "val1", entry.Data["key1"])

	// verify logger set in ctx retains fields
	verifyLogger := GetCtxLogger(resultCtx)
	verifyLogger.Error("newest-test")
	entry = testLogger.LastEntry()

	assert.Equal(t, "newest-test", entry.Message)
	assert.Equal(t, "val1", entry.Data["key1"])
}

func TestSlogLogger(t *testing.T) {
	oldEnvironment := conf.GetEnv("DEPLOYMENT_TARGET")
	environment := uuid.New()
	conf.SetEnv(t, "DEPLOYMENT_TARGET", environment)
	t.Cleanup(func() { conf.SetEnv(t, "DEPLOYMENT_TARGET", oldEnvironment) })
	application := "test_app"

	var output bytes.Buffer
	logger := slogLoggerFromHandler(slog.NewJSONHandler(&output, nil), application)
	logger.Info("test message")
	var logJson map[string]string
	err := json.Unmarshal(output.Bytes(), &logJson)

	assert.Nil(t, err)
	assert.Equal(t, "test message", logJson["msg"])
	assert.Equal(t, application, logJson["application"])
	assert.Equal(t, environment, logJson["environment"])
	assert.Equal(t, "bcda", logJson["source_app"])
	assert.Equal(t, constants.Version, logJson["version"])
}

func newTestLogger(f logrus.Formatter) (*logrus.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	l := logrus.New()
	l.SetOutput(&buf)
	l.SetFormatter(f)
	return l, &buf
}

func TestFormatterWrapper_Loggers(t *testing.T) {
	f := NewFormatterWrapper(&logrus.JSONFormatter{}, constants.SensitiveValueRedacted, mbiRex)
	var dl *logrus.Logger

	switch v := defaultFieldLogger("").(type) {
	case *logrus.Logger:
		dl = v
	case *logrus.Entry:
		dl = v.Logger
	default:
		dl = logrus.StandardLogger()
	}

	dl.SetFormatter(f)

	l := newLogger()
	l.SetFormatter(f)

	var buf bytes.Buffer
	tests := []struct {
		name      string
		logger    *logrus.Logger
		buf       *bytes.Buffer
		fields    logrus.Fields
		msg       string
		sanitized bool
	}{
		{"newLogger test", l, &buf, logrus.Fields{"newlogger data field": m}, "info", true},
		{"newLogger no sensitive data", l, &buf, logrus.Fields{"newlogger data field": "1SY2C-00AA00"}, "info", false},
		{"newLogger mbi in msg field", l, &buf, logrus.Fields{"newlogger data field": "non sensitive data"}, m, true},
		{"newLogger mbi in msg and data field", l, &buf, logrus.Fields{"newlogger data field": m}, m, true},
		{"defaultLogger test", dl, &buf, logrus.Fields{"default data field": m}, "", true},
		{"defaultLogger no sensitive data", dl, &buf, logrus.Fields{"default data field": "1SY2C-00AA00"}, "info", false},
		{"defaultLogger mbi in msg field", dl, &buf, logrus.Fields{"default data field": "non sensitive data"}, m, true},
		{"defaultLogger mbi in msg and data field", dl, &buf, logrus.Fields{"default data field": m}, m, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf.Reset()
			tt.logger.SetOutput(&buf)
			tt.logger.WithFields(tt.fields).Info(tt.msg)

			v := json.Valid(buf.Bytes())
			require.True(t, v)

			var expected map[string]interface{}
			err := json.Unmarshal(buf.Bytes(), &expected)
			require.NoError(t, err)

			var hasSanitized bool
			for _, v := range expected {
				switch v := v.(type) {
				case string:
					if tt.sanitized {
						// check sensitive value not in logs
						if strings.Contains(v, m) {
							assert.Fail(t, "sensitive value found in log entry")
						}
						// check replacement string exists
						if strings.Contains(v, constants.SensitiveValueRedacted) {
							hasSanitized = true
						}
					} else {
						// if no sensitive data, no replacement string should be present
						require.NotContains(t, v, constants.SensitiveValueRedacted)
					}

				default:
					break
				}

			}
			// make sure sanitized replacement string has been written
			if tt.sanitized {
				require.True(t, hasSanitized)
			}

		})
	}
}

func TestFormatterWrapper_New(t *testing.T) {
	f := NewFormatterWrapper(&logrus.JSONFormatter{}, constants.SensitiveValueRedacted, mbiRex)
	l, buf := newTestLogger(f)
	l.WithFields(logrus.Fields{"data field": "1SY2C00AA00"}).Info("mbi posted in msg field 1SY2C00AA00")

	v := json.Valid(buf.Bytes())
	require.True(t, v)
	var expected map[string]interface{}
	err := json.Unmarshal(buf.Bytes(), &expected)
	require.NoError(t, err)

	require.Equal(t, expected["data field"], constants.SensitiveValueRedacted)
	require.Contains(t, expected["msg"], constants.SensitiveValueRedacted)
}

func TestSerializedFormatter_NestedStruct(t *testing.T) {
	f := NewFormatterWrapper(&logrus.JSONFormatter{}, constants.SensitiveValueRedacted, mbiRex)
	l, buf := newTestLogger(f)
	type testlog struct {
		Foo string `json:"foo"`
		MBI string `json:"mbi"`
	}

	l.WithField("creds", testlog{Foo: "a test value", MBI: "to be sanitized value " + m}).Info("request started")

	var actual struct {
		TestLog testlog `json:"creds"`
	}
	err := json.Unmarshal(buf.Bytes(), &actual)
	require.NoError(t, err)

	assert.Contains(t, actual.TestLog.MBI, constants.SensitiveValueRedacted)
	assert.Equal(t, actual.TestLog.Foo, "a test value")

}
