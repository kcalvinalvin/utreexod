// Copyright (c) 2013-2017 The btcsuite developers
// Copyright (c) 2017 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package node

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/utreexo/utreexod/addrmgr"
	"github.com/utreexo/utreexod/bdkwallet"
	"github.com/utreexo/utreexod/blockchain"
	"github.com/utreexo/utreexod/blockchain/indexers"
	"github.com/utreexo/utreexod/connmgr"
	"github.com/utreexo/utreexod/database"
	"github.com/utreexo/utreexod/electrum"
	"github.com/utreexo/utreexod/mempool"
	"github.com/utreexo/utreexod/mining"
	"github.com/utreexo/utreexod/mining/cpuminer"
	"github.com/utreexo/utreexod/netsync"
	"github.com/utreexo/utreexod/peer"
	"github.com/utreexo/utreexod/txscript"
	"github.com/btcsuite/btcd/v2transport"
	"github.com/utreexo/utreexod/wallet"

	"github.com/btcsuite/btclog"
	"github.com/jrick/logrotate/rotator"
)

const maxRecentLogLines = 500

var (
	logMu          sync.RWMutex
	logSink        func(string)
	recentLogLines []string
)

// SetLogSink installs an optional callback invoked for every formatted log line.
func SetLogSink(fn func(string)) {
	logMu.Lock()
	logSink = fn
	logMu.Unlock()
}

// RecentLogs returns up to the last limit log lines captured in memory.
func RecentLogs(limit int) []string {
	logMu.RLock()
	defer logMu.RUnlock()
	if limit <= 0 || limit > len(recentLogLines) {
		limit = len(recentLogLines)
	}
	out := make([]string, limit)
	copy(out, recentLogLines[len(recentLogLines)-limit:])
	return out
}

// logWriter implements an io.Writer that outputs to standard output, an
// optional initialized log rotator, an in-memory ring buffer, and an optional
// embedded log sink callback.
type logWriter struct{}

func (logWriter) Write(p []byte) (n int, err error) {
	os.Stdout.Write(p)

	logMu.Lock()
	rot := logRotator
	sink := logSink
	line := strings.TrimRight(string(p), "\r\n")
	if line != "" {
		recentLogLines = append(recentLogLines, line)
		if len(recentLogLines) > maxRecentLogLines {
			recentLogLines = recentLogLines[len(recentLogLines)-maxRecentLogLines:]
		}
	}
	logMu.Unlock()

	if rot != nil {
		rot.Write(p)
	}
	if sink != nil && line != "" {
		sink(line)
	}
	return len(p), nil
}

// Loggers per subsystem.  A single backend logger is created and all subsytem
// loggers created from it will write to the backend.  When adding new
// subsystems, add the subsystem logger variable here and to the
// subsystemLoggers map.
//
// Loggers can not be used before the log rotator has been initialized with a
// log file.  This must be performed early during application startup by calling
// initLogRotator.
var (
	// backendLog is the logging backend used to create all subsystem loggers.
	// The backend must not be used before the log rotator has been initialized,
	// or data races and/or nil pointer dereferences will occur.
	backendLog = btclog.NewBackend(logWriter{})

	// logRotator is one of the logging outputs.  It should be closed on
	// application shutdown.
	logRotator *rotator.Rotator

	adxrLog = backendLog.Logger("ADXR")
	amgrLog = backendLog.Logger("AMGR")
	cmgrLog = backendLog.Logger("CMGR")
	bcdbLog = backendLog.Logger("BCDB")
	btcdLog = backendLog.Logger("BTCD")
	chanLog = backendLog.Logger("CHAN")
	discLog = backendLog.Logger("DISC")
	indxLog = backendLog.Logger("INDX")
	minrLog = backendLog.Logger("MINR")
	peerLog = backendLog.Logger("PEER")
	rpcsLog = backendLog.Logger("RPCS")
	scrpLog = backendLog.Logger("SCRP")
	srvrLog = backendLog.Logger("SRVR")
	syncLog = backendLog.Logger("SYNC")
	txmpLog = backendLog.Logger("TXMP")
	v2trLog = backendLog.Logger(v2transport.Subsystem)
	wlltLog = backendLog.Logger("WLLT")
	elecLog = backendLog.Logger("ELEC")
	bdkwLog = backendLog.Logger("BDKW")
)

// Initialize package-global logger variables.
func init() {
	addrmgr.UseLogger(amgrLog)
	connmgr.UseLogger(cmgrLog)
	database.UseLogger(bcdbLog)
	blockchain.UseLogger(chanLog)
	indexers.UseLogger(indxLog)
	mining.UseLogger(minrLog)
	cpuminer.UseLogger(minrLog)
	peer.UseLogger(peerLog)
	txscript.UseLogger(scrpLog)
	netsync.UseLogger(syncLog)
	mempool.UseLogger(txmpLog)
	v2transport.UseLogger(v2trLog)
	wallet.UseLogger(wlltLog)
	electrum.UseLogger(elecLog)
	bdkwallet.UseLogger(bdkwLog)
}

// subsystemLoggers maps each subsystem identifier to its associated logger.
var subsystemLoggers = map[string]btclog.Logger{
	"ADXR": adxrLog,
	"AMGR": amgrLog,
	"CMGR": cmgrLog,
	"BCDB": bcdbLog,
	"BTCD": btcdLog,
	"CHAN": chanLog,
	"DISC": discLog,
	"INDX": indxLog,
	"MINR": minrLog,
	"PEER": peerLog,
	"RPCS": rpcsLog,
	"SCRP": scrpLog,
	"SRVR": srvrLog,
	"SYNC": syncLog,
	"TXMP":                txmpLog,
	v2transport.Subsystem: v2trLog,
	"WLLT":                wlltLog,
	"ELEC": elecLog,
	"BDKW": bdkwLog,
}

// initLogRotatorErr initializes the logging rotator and returns any error
// instead of exiting the process.
func initLogRotatorErr(logFile string) error {
	logDir, _ := filepath.Split(logFile)
	if err := os.MkdirAll(logDir, 0700); err != nil {
		return fmt.Errorf("failed to create log directory: %w", err)
	}
	r, err := rotator.New(logFile, 10*1024, false, 0)
	if err != nil {
		return fmt.Errorf("failed to create file rotator: %w", err)
	}

	logMu.Lock()
	logRotator = r
	logMu.Unlock()
	return nil
}

func closeLogRotator() {
	logMu.Lock()
	r := logRotator
	logRotator = nil
	logMu.Unlock()
	if r != nil {
		_ = r.Close()
	}
}

// initLogRotator initializes the logging rotater to write logs to logFile and
// create roll files in the same directory.  It must be called before the
// package-global log rotater variables are used.
func initLogRotator(logFile string) {
	if err := initLogRotatorErr(logFile); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

// setLogLevel sets the logging level for provided subsystem.  Invalid
// subsystems are ignored.  Uninitialized subsystems are dynamically created as
// needed.
func setLogLevel(subsystemID string, logLevel string) {
	// Ignore invalid subsystems.
	logger, ok := subsystemLoggers[subsystemID]
	if !ok {
		return
	}

	// Defaults to info if the log level is invalid.
	level, _ := btclog.LevelFromString(logLevel)
	logger.SetLevel(level)
}

// setLogLevels sets the log level for all subsystem loggers to the passed
// level.  It also dynamically creates the subsystem loggers as needed, so it
// can be used to initialize the logging system.
func setLogLevels(logLevel string) {
	// Configure all sub-systems with the new logging level.  Dynamically
	// create loggers as needed.
	for subsystemID := range subsystemLoggers {
		setLogLevel(subsystemID, logLevel)
	}
}

// directionString is a helper function that returns a string that represents
// the direction of a connection (inbound or outbound).
func directionString(inbound bool) string {
	if inbound {
		return "inbound"
	}
	return "outbound"
}

// pickNoun returns the singular or plural form of a noun depending
// on the count n.
func pickNoun(n uint64, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}
