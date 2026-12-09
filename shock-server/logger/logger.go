// Package logger implements async log web api messages
package logger

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/MG-RAST/Shock/shock-server/conf"
)

// Levels used by Shock; levelCritical is printed as CRITICAL.
const (
	levelDebug    = slog.LevelDebug
	levelInfo     = slog.LevelInfo
	levelWarning  = slog.LevelWarn
	levelError    = slog.LevelError
	levelCritical = slog.Level(12)
)

var Log *Logger

//type level int
type m struct {
	log     string
	lvl     slog.Level
	message string
}

type Logger struct {
	queue chan m
	logs  map[string]*slog.Logger
}

// Initialialize sets up package var Log for use in Info(), Error(), and Perf()
func Initialize() {
	Log = New()
	go Log.Handle()
}

func Debug(level int, format string, a ...interface{}) {
	Log.Debug(level, format, a...)
	return
}

// Info is a short cut function that uses package initialized logger
func Info(message string) {
	Log.Info(message)
	return
}
func Infof(format string, a ...interface{}) {
	Log.Info(fmt.Sprintf(format, a...))
	return
}

// Error is a short cut function that uses package initialized logger and error log
func Error(message string) {
	Log.Error(message)
	return
}

func Errorf(format string, a ...interface{}) {
	Log.Error(fmt.Sprintf(format, a...))
	return
}

// Warning is a short cut function that uses package initialized logger and error log
func Warning(message string) {
	Log.Log("error", levelWarning, message)
	return
}

// Warningf is a formatted warning short cut
func Warningf(format string, a ...interface{}) {
	Log.Log("error", levelWarning, fmt.Sprintf(format, a...))
	return
}

// Debugf is a formatted debug short cut
func Debugf(level int, format string, a ...interface{}) {
	Debug(level, format, a...)
	return
}

// Trace is a short cut function for trace logging
func Trace(message string) {
	if conf.LOG_TRACE {
		Log.Info(message)
	}
	return
}

// Tracef is a formatted trace short cut
func Tracef(format string, a ...interface{}) {
	if conf.LOG_TRACE {
		Log.Info(fmt.Sprintf(format, a...))
	}
	return
}

// Perf is a short cut function that uses package initialized logger and performance log
func Perf(message string) {
	Log.Perf(message)
	return
}

// New configures and returns a new logger with the access, error and perf
// logs. Each writes to PATH_LOGS/<name>.log and/or the console, depending on
// LOG_OUTPUT; files are rotated daily when LOG_ROTATE is set. Messages are
// written by the goroutine started in Initialize (see Handle).
func New() *Logger {
	l := &Logger{queue: make(chan m, 1024), logs: map[string]*slog.Logger{}}

	fmt.Printf("conf.LOG_OUTPUT: %s\n", conf.LOG_OUTPUT)
	toFile := conf.LOG_OUTPUT == "file" || conf.LOG_OUTPUT == "both"
	toConsole := conf.LOG_OUTPUT == "console" || conf.LOG_OUTPUT == "both"
	if toFile {
		fmt.Printf("conf.PATH_LOGS: %s\n", conf.PATH_LOGS)
	}

	for _, name := range []string{"access", "error", "perf"} {
		var writers []io.Writer
		if toFile {
			f, err := openLogFile(conf.PATH_LOGS+"/"+name+".log", conf.LOG_ROTATE)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: error creating %s log file: %s\n", name, err.Error())
				os.Exit(1)
			}
			writers = append(writers, f)
		}
		if toConsole {
			writers = append(writers, os.Stdout)
		}
		h := slog.NewTextHandler(io.MultiWriter(writers...), &slog.HandlerOptions{
			Level: levelDebug,
			ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
				if a.Key == slog.LevelKey && a.Value.Any().(slog.Level) == levelCritical {
					a.Value = slog.StringValue("CRITICAL")
				}
				return a
			},
		})
		l.logs[name] = slog.New(h).With("log", name)
	}
	// debug messages go to the error log
	l.logs["debug"] = l.logs["error"]

	return l
}

func (l *Logger) Handle() {
	for {
		m := <-l.queue
		if lg, ok := l.logs[m.log]; ok {
			lg.Log(context.Background(), m.lvl, m.message)
		}
	}
}

func (l *Logger) Log(log string, lvl slog.Level, message string) {
	l.queue <- m{log: log, lvl: lvl, message: message}
	return
}

// func (l *Logger) Debug(log string, message string) {
// 	l.Log(log, levelDebug, message)
// 	return
// }
func (l *Logger) Debug(level int, format string, a ...interface{}) {
	if level <= conf.DEBUG_LEVEL {
		l.Log("debug", levelDebug, fmt.Sprintf(format, a...))
	}
	return
}

func (l *Logger) Warning(log string, message string) {
	l.Log(log, levelWarning, message)
	return
}

func (l *Logger) Info(message string) {
	l.Log("access", levelInfo, message)
	return
}

func (l *Logger) Critical(log string, message string) {
	l.Log(log, levelCritical, message)
	return
}

func (l *Logger) Error(message string) {
	l.Log("error", levelError, message)
	return
}

func (l *Logger) Perf(message string) {
	l.Log("perf", levelInfo, message)
	return
}
