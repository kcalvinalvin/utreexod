// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package node

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/utreexo/utreexod/bip183"
	"github.com/utreexo/utreexod/blockchain"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/database"
	"github.com/utreexo/utreexod/mempool"
	"github.com/utreexo/utreexod/netsync"
	"github.com/utreexo/utreexod/utreexoblock"
	"github.com/utreexo/utreexod/wallet"
)

var (
	// embeddedMu serializes embedded node lifecycles because the underlying
	// utreexod daemon relies on package-scoped cfg and activeNetParams.
	embeddedMu     sync.Mutex
	activeEmbedded *EmbeddedNode
)

// EmbeddedConfig configures an in-process utreexod CSN + WatchOnlyWallet +
// local Electrum server tailored for mobile and embedded applications.
type EmbeddedConfig struct {
	DataDir            string
	Network            string // "mainnet", "signet", "testnet", "regtest", "simnet"
	ElectrumListenAddr string // default "127.0.0.1:50001"; use "127.0.0.1:0" for ephemeral port
	PruneMiB           uint64 // default 550 (0 disables pruning; allowed for regtest/tests)
	MaxPeers           int    // default 8
	MemoryLimitMiB     int64  // default 384
	AssumeUtreexo      bool   // default true (ignored on regtest/simnet)
	DisableDNSSeed     bool
	AddPeers           []string
	ConnectPeers       []string
	Bip84Xpubs         []string
	WatchAddresses     []string
	LogLevel           string
	EnableLogFile      bool
	OnLog              func(line string)
	OnStateChanged     func(state, detail string)
	OnBlockConnected   func(height int32, hash string)
}

// NodeStatus is a thread-safe snapshot of the embedded node's runtime state.
type NodeStatus struct {
	Running             bool     `json:"running"`
	State               string   `json:"state"`
	Network             string   `json:"network"`
	Version             string   `json:"version"`
	BlockHeight         int32    `json:"blockHeight"`
	BlockHash           string   `json:"blockHash"`
	BlockTime           int64    `json:"blockTime"`
	HeaderHeight        int32    `json:"headerHeight"`
	HeaderHash          string   `json:"headerHash"`
	AssumeUtreexoHeight int32    `json:"assumeUtreexoHeight"`
	Synced              bool     `json:"synced"`
	SyncProgress        float64  `json:"syncProgress"`
	PeerCount           int      `json:"peerCount"`
	UtreexoPeerCount    int      `json:"utreexoPeerCount"`
	NumLeaves           uint64   `json:"numLeaves"`
	Roots               []string `json:"roots"`
	ElectrumAddr        string   `json:"electrumAddr"`
	BytesReceived       uint64   `json:"bytesReceived"`
	BytesSent           uint64   `json:"bytesSent"`
	MempoolCount        int      `json:"mempoolCount"`
	FeeRateSatPerVB     float64  `json:"feeRateSatPerVB"`
	HeapInUseBytes      uint64   `json:"heapInUseBytes"`
}

// PeerInfo describes a connected Bitcoin P2P peer.
type PeerInfo struct {
	ID             int32  `json:"id"`
	Addr           string `json:"addr"`
	UserAgent      string `json:"userAgent"`
	StartingHeight int32  `json:"startingHeight"`
	LastBlock      int32  `json:"lastBlock"`
	Utreexo        bool   `json:"utreexo"`
	Inbound        bool   `json:"inbound"`
	BytesSent      uint64 `json:"bytesSent"`
	BytesReceived  uint64 `json:"bytesReceived"`
	PingMicros     int64  `json:"pingMicros"`
}

// EmbeddedNode manages an in-process utreexod server without os.Exit or
// process-level signal handlers.
type EmbeddedNode struct {
	mu           sync.RWMutex
	srv          *server
	db           database.DB
	netParams    *params
	electrumAddr string
	state        string
	stopOnce     sync.Once
	interrupt    chan struct{}
	stopped      atomic.Bool
	onState      func(state, detail string)
	onBlock      func(height int32, hash string)
}

// Version returns the utreexod semantic version string.
func Version() string {
	return version()
}

func selectNetParams(network string) (*params, error) {
	switch strings.ToLower(strings.TrimSpace(network)) {
	case "", "mainnet", "main", "bitcoin":
		return &mainNetParams, nil
	case "signet":
		return &sigNetParams, nil
	case "testnet", "testnet3":
		return &testNet3Params, nil
	case "regtest", "regression":
		return &regressionNetParams, nil
	case "simnet":
		return &simNetParams, nil
	default:
		return nil, fmt.Errorf("unsupported network %q (expected mainnet, signet, testnet, regtest, or simnet)", network)
	}
}

func bip84VersionForNet(net wire.BitcoinNet) wallet.HDVersion {
	if net == chaincfg.MainNetParams.Net {
		return wallet.HDVersionMainNetBIP0084
	}
	return wallet.HDVersionTestNetBIP0084
}

// StartEmbedded initializes and starts an embedded utreexod CSN instance.
func StartEmbedded(ec EmbeddedConfig) (*EmbeddedNode, error) {
	if strings.TrimSpace(ec.DataDir) == "" {
		return nil, errors.New("dataDir must not be empty")
	}

	netParams, err := selectNetParams(ec.Network)
	if err != nil {
		return nil, err
	}

	embeddedMu.Lock()
	if activeEmbedded != nil && !activeEmbedded.stopped.Load() {
		embeddedMu.Unlock()
		return nil, errors.New("an embedded utreexod node is already running")
	}
	defer func() {
		if activeEmbedded == nil {
			embeddedMu.Unlock()
		}
	}()

	// Configure mobile-friendly Go GC and memory ceiling before opening DBs.
	debug.SetGCPercent(25)
	memLimitMiB := ec.MemoryLimitMiB
	if memLimitMiB <= 0 {
		memLimitMiB = 384
	}
	debug.SetMemoryLimit(memLimitMiB * 1024 * 1024)

	maxPeers := ec.MaxPeers
	if maxPeers <= 0 {
		maxPeers = 8
	}

	electrumAddr := strings.TrimSpace(ec.ElectrumListenAddr)
	if electrumAddr == "" {
		electrumAddr = "127.0.0.1:50001"
	}
	if _, _, err := net.SplitHostPort(electrumAddr); err != nil {
		return nil, fmt.Errorf("invalid electrumListenAddr %q: %w", electrumAddr, err)
	}

	pruneMiB := ec.PruneMiB
	if pruneMiB != 0 && pruneMiB < pruneMinSize {
		pruneMiB = pruneMinSize
	}

	logLevel := strings.TrimSpace(ec.LogLevel)
	if logLevel == "" {
		logLevel = defaultLogLevel
	}
	if !validLogLevel(logLevel) {
		logLevel = defaultLogLevel
	}

	networkDataDir := filepath.Join(ec.DataDir, netName(netParams))
	networkLogDir := filepath.Join(ec.DataDir, defaultLogDirname, netName(netParams))
	if err := os.MkdirAll(networkDataDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create datadir: %w", err)
	}

	SetLogSink(ec.OnLog)
	setLogLevels(logLevel)
	if ec.EnableLogFile {
		if err := initLogRotatorErr(filepath.Join(networkLogDir, defaultLogFilename)); err != nil {
			btcdLog.Warnf("Continuing without file log rotator: %v", err)
		}
	}

	// Build normalized configuration without touching CLI flags or os.Exit.
	activeNetParams = netParams
	noAssume := !ec.AssumeUtreexo
	if netParams.Net == wire.TestNet || netParams.Net == wire.SimNet {
		// Regtest and simnet do not have AssumeUtreexo checkpoints.
		noAssume = true
	}

	xpubMap := make(map[string]string, len(ec.Bip84Xpubs))
	for _, xpub := range ec.Bip84Xpubs {
		xpub = strings.TrimSpace(xpub)
		if xpub != "" {
			xpubMap[xpub] = "p2wpkh"
		}
	}

	watchAddrs := make([]string, 0, len(ec.WatchAddresses))
	for _, a := range ec.WatchAddresses {
		a = strings.TrimSpace(a)
		if a != "" {
			watchAddrs = append(watchAddrs, a)
		}
	}

	addPeers := normalizeAddresses(ec.AddPeers, netParams.DefaultPort)
	connectPeers := normalizeAddresses(ec.ConnectPeers, netParams.DefaultPort)

	cfg = &config{
		DataDir:                          networkDataDir,
		LogDir:                           networkLogDir,
		DebugLevel:                       logLevel,
		DbType:                           defaultDbType,
		SigCacheMaxSize:                  10000,
		UtxoCacheMaxSizeMiB:              32,
		NoUtreexo:                        false,
		Prune:                            pruneMiB,
		TestNet3:                         netParams.Net == wire.TestNet3,
		RegressionTest:                   netParams.Net == wire.TestNet,
		SimNet:                           netParams.Net == wire.SimNet,
		SigNet:                           netParams.Net == wire.SigNet,
		DisableTLS:                       true,
		DisableRPC:                       true,
		DisableListen:                    true,
		NoOnion:                          true,
		DisableDNSSeed:                   ec.DisableDNSSeed,
		AddPeers:                         addPeers,
		ConnectPeers:                     connectPeers,
		MaxPeers:                         maxPeers,
		TrickleInterval:                  defaultTrickleInterval,
		BanDuration:                      defaultBanDuration,
		BanThreshold:                     defaultBanThreshold,
		NoAssumeUtreexo:                  noAssume,
		MaxOrphanTxs:                     32,
		MinRelayTxFee:                    mempool.DefaultMinRelayTxFee.ToBTC(),
		FreeTxRelayLimit:                 defaultFreeTxRelayLimit,
		BlockMinSize:                     defaultBlockMinSize,
		BlockMaxSize:                     defaultBlockMaxSize,
		BlockMinWeight:                   defaultBlockMinWeight,
		BlockMaxWeight:                   defaultBlockMaxWeight,
		NoBdkWallet:                      true,
		WatchOnlyWallet:                  true,
		RegisterAddressToWatchOnlyWallet: watchAddrs,
		ElectrumListeners:                []string{electrumAddr},
		DisableElectrum:                  false,
		lookup:                           net.LookupIP,
		dial:                             net.DialTimeout,
		oniondial: func(string, string, time.Duration) (net.Conn, error) {
			return nil, errors.New("tor has been disabled")
		},
		minRelayTxFee:   mempool.DefaultMinRelayTxFee,
		extendedPubkeys: xpubMap,
	}

	if ec.OnStateChanged != nil {
		ec.OnStateChanged("starting", "Opening blockchain database")
	}

	db, err := openOrCreateBlockDB(networkDataDir, defaultDbType, netParams.Net)
	if err != nil {
		closeLogRotator()
		return nil, fmt.Errorf("failed to open block database: %w", err)
	}

	if err := pruneChecks(db); err != nil {
		_ = db.Close()
		closeLogRotator()
		return nil, err
	}

	interrupt := make(chan struct{})
	srv, err := newServer(nil, nil, nil, db, netParams.Params, interrupt)
	if err != nil {
		_ = db.Close()
		closeLogRotator()
		return nil, fmt.Errorf("failed to create utreexod server: %w", err)
	}

	boundElectrum := electrumAddr
	if srv.electrumServer != nil {
		if addrs := srv.electrumServer.ListenAddrs(); len(addrs) > 0 {
			boundElectrum = addrs[0]
		}
	}

	en := &EmbeddedNode{
		srv:          srv,
		db:           db,
		netParams:    netParams,
		electrumAddr: boundElectrum,
		state:        "running",
		interrupt:    interrupt,
		onState:      ec.OnStateChanged,
		onBlock:      ec.OnBlockConnected,
	}

	// Never let netsync terminate the mobile host process with os.Exit.
	netsync.SetFatalHandler(func(reason string) {
		en.mu.Lock()
		en.state = "error"
		en.mu.Unlock()
		if en.onState != nil {
			en.onState("error", reason)
		}
		go func() {
			_ = en.Stop()
		}()
	})

	if en.onBlock != nil {
		srv.chain.Subscribe(func(n *blockchain.Notification) {
			if n.Type == blockchain.NTBlockConnected {
				if blk, ok := n.Data.(*utreexoblock.Block); ok {
					en.onBlock(blk.Height(), blk.Hash().String())
				}
			}
		})
	}

	activeEmbedded = en
	embeddedMu.Unlock()

	srv.Start()
	btcdLog.Infof("Embedded utreexod started (net=%s, electrum=%s, assumeutreexo=%v, prune=%d MiB)",
		netName(netParams), boundElectrum, !cfg.NoAssumeUtreexo, cfg.Prune)

	if en.onState != nil {
		en.onState("running", boundElectrum)
	}

	return en, nil
}

func openOrCreateBlockDB(dataDir, dbType string, net wire.BitcoinNet) (database.DB, error) {
	dbPath := filepath.Join(dataDir, blockDbNamePrefix+"_"+dbType)
	db, err := database.Open(dbType, dbPath, net)
	if err != nil {
		if dbErr, ok := err.(database.Error); !ok || dbErr.ErrorCode != database.ErrDbDoesNotExist {
			return nil, err
		}
		if mkErr := os.MkdirAll(dataDir, 0700); mkErr != nil {
			return nil, mkErr
		}
		db, err = database.Create(dbType, dbPath, net)
		if err != nil {
			return nil, err
		}
	}
	return db, nil
}

// Stop gracefully shuts down the embedded server, flushes wallet/chain/DB state,
// and releases resources. Safe to call multiple times.
func (n *EmbeddedNode) Stop() error {
	if n == nil {
		return nil
	}

	var stopErr error
	n.stopOnce.Do(func() {
		n.mu.Lock()
		if n.state != "error" {
			n.state = "stopping"
		}
		onState := n.onState
		n.mu.Unlock()

		if onState != nil {
			onState("stopping", "Flushing database and stopping peers")
		}

		close(n.interrupt)

		if n.srv != nil {
			if err := n.srv.Stop(); err != nil {
				stopErr = err
			}
			n.srv.WaitForShutdown()
		}
		if n.db != nil {
			if err := n.db.Close(); err != nil && stopErr == nil {
				stopErr = err
			}
		}

		netsync.SetFatalHandler(nil)
		closeLogRotator()
		n.stopped.Store(true)

		embeddedMu.Lock()
		if activeEmbedded == n {
			activeEmbedded = nil
		}
		embeddedMu.Unlock()

		n.mu.Lock()
		if n.state != "error" {
			n.state = "stopped"
		}
		n.mu.Unlock()

		if onState != nil {
			onState("stopped", "")
		}
		debug.FreeOSMemory()
	})
	return stopErr
}

// IsRunning reports whether the embedded node is currently running.
func (n *EmbeddedNode) IsRunning() bool {
	if n == nil {
		return false
	}
	return !n.stopped.Load()
}

// ElectrumAddr returns the bound host:port of the embedded Electrum server.
func (n *EmbeddedNode) ElectrumAddr() string {
	if n == nil {
		return ""
	}
	return n.electrumAddr
}

// RegisterBip84Xpub registers a BIP84 account extended public key (xpub/tpub)
// with the watch-only wallet so utreexod tracks its UTXOs and Utreexo proofs.
func (n *EmbeddedNode) RegisterBip84Xpub(xpub string) error {
	if n == nil || n.stopped.Load() {
		return errors.New("node is not running")
	}
	if n.srv.watchOnlyWallet == nil {
		return errors.New("watch-only wallet is not enabled")
	}
	xpub = strings.TrimSpace(xpub)
	if xpub == "" {
		return errors.New("xpub must not be empty")
	}
	hdVer := bip84VersionForNet(n.netParams.Net)
	return n.srv.watchOnlyWallet.RegisterExtendedPubkey(xpub, &hdVer)
}

// RegisterAddress registers a single Bitcoin address with the watch-only wallet.
func (n *EmbeddedNode) RegisterAddress(address string) error {
	if n == nil || n.stopped.Load() {
		return errors.New("node is not running")
	}
	if n.srv.watchOnlyWallet == nil {
		return errors.New("watch-only wallet is not enabled")
	}
	return n.srv.watchOnlyWallet.RegisterAddress(strings.TrimSpace(address))
}

// BroadcastTxHex proves (via WatchOnlyWallet), validates, and broadcasts a raw
// serialized Bitcoin transaction encoded as hexadecimal, returning its txid.
func (n *EmbeddedNode) BroadcastTxHex(rawTxHex string) (string, error) {
	if n == nil || n.stopped.Load() {
		return "", errors.New("node is not running")
	}
	rawTxHex = strings.TrimSpace(rawTxHex)
	rawBytes, err := hex.DecodeString(rawTxHex)
	if err != nil {
		return "", fmt.Errorf("invalid tx hex: %w", err)
	}

	var msgTx wire.MsgTx
	if err := msgTx.Deserialize(bytes.NewReader(rawBytes)); err != nil {
		return "", fmt.Errorf("failed to deserialize tx: %w", err)
	}

	tx := btcutil.NewTx(&msgTx)
	var udata *bip183.UData
	if n.srv.watchOnlyWallet != nil && n.srv.chain.IsUtreexoViewActive() {
		udata, err = n.srv.watchOnlyWallet.ProveTx(tx)
		if err != nil {
			return "", fmt.Errorf("failed to generate utreexo proof for tx: %w", err)
		}
	}

	acceptedTxs, err := n.srv.txMemPool.ProcessTransaction(tx, udata, false, false, 0)
	if err != nil {
		return "", fmt.Errorf("mempool rejected tx: %w", err)
	}
	if len(acceptedTxs) == 0 || !acceptedTxs[0].Tx.Hash().IsEqual(tx.Hash()) {
		n.srv.txMemPool.RemoveTransaction(tx, true)
		return "", fmt.Errorf("transaction %s was not accepted", tx.Hash())
	}

	txD := acceptedTxs[0]
	n.srv.relayTransactions(acceptedTxs)
	iv := wire.NewInvVect(wire.InvTypeTx, txD.Tx.Hash())
	n.srv.AddRebroadcastInventory(iv, txD)
	n.srv.AnnounceNewTransactions([]*mempool.TxDesc{txD})

	return tx.Hash().String(), nil
}

// Status returns a snapshot of the node's chain, Utreexo accumulator, peer,
// mempool, and memory state.
func (n *EmbeddedNode) Status() NodeStatus {
	if n == nil {
		return NodeStatus{State: "stopped", Version: version()}
	}

	n.mu.RLock()
	state := n.state
	n.mu.RUnlock()

	st := NodeStatus{
		Running:      !n.stopped.Load(),
		State:        state,
		Network:      netName(n.netParams),
		Version:      version(),
		ElectrumAddr: n.electrumAddr,
		Roots:        []string{},
	}

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	st.HeapInUseBytes = memStats.HeapInuse

	if n.stopped.Load() || n.srv == nil {
		return st
	}

	bestSnap := n.srv.chain.BestSnapshot()
	if bestSnap != nil {
		st.BlockHeight = bestSnap.Height
		st.BlockHash = bestSnap.Hash.String()
		st.BlockTime = bestSnap.MedianTime.Unix()
	}

	headerHash, headerHeight := n.srv.chain.BestHeader()
	st.HeaderHeight = headerHeight
	st.HeaderHash = headerHash.String()

	st.AssumeUtreexoHeight = n.srv.chain.AssumeUtreexoHeight()
	st.Synced = n.srv.syncManager.IsCurrent()
	st.SyncProgress = computeSyncProgress(
		st.BlockHeight, st.HeaderHeight, st.AssumeUtreexoHeight, st.Synced,
	)

	if bestSnap != nil && n.srv.chain.IsUtreexoViewActive() {
		if view, err := n.srv.chain.FetchUtreexoViewpoint(&bestSnap.Hash); err == nil && view != nil {
			st.NumLeaves = view.NumLeaves()
			for _, r := range view.GetRoots() {
				st.Roots = append(st.Roots, hex.EncodeToString(r[:]))
			}
		}
	}

	peers := (&rpcConnManager{n.srv}).ConnectedPeers()
	st.PeerCount = len(peers)
	for _, p := range peers {
		if p.ToPeer().Services()&bip183.SFNodeUtreexo != 0 {
			st.UtreexoPeerCount++
		}
	}

	st.BytesReceived, st.BytesSent = n.srv.NetTotals()
	if n.srv.txMemPool != nil {
		st.MempoolCount = n.srv.txMemPool.Count()
	}
	if n.srv.feeEstimator != nil {
		if btcPerKB, err := n.srv.feeEstimator.EstimateFee(6); err == nil && btcPerKB > 0 {
			// 1 BTC/kB = 100,000 sat/vB.
			st.FeeRateSatPerVB = math.Round(float64(btcPerKB)*1e5*10) / 10
		}
	}

	return st
}

// Peers returns information about all currently connected P2P peers.
func (n *EmbeddedNode) Peers() []PeerInfo {
	if n == nil || n.stopped.Load() || n.srv == nil {
		return []PeerInfo{}
	}

	rawPeers := (&rpcConnManager{n.srv}).ConnectedPeers()
	out := make([]PeerInfo, 0, len(rawPeers))
	for _, rp := range rawPeers {
		p := rp.ToPeer()
		if p == nil {
			continue
		}
		out = append(out, PeerInfo{
			ID:             p.ID(),
			Addr:           p.Addr(),
			UserAgent:      p.UserAgent(),
			StartingHeight: p.StartingHeight(),
			LastBlock:      p.LastBlock(),
			Utreexo:        p.Services()&bip183.SFNodeUtreexo != 0,
			Inbound:        p.Inbound(),
			BytesSent:      p.BytesSent(),
			BytesReceived:  p.BytesReceived(),
			PingMicros:     p.LastPingMicros(),
		})
	}
	return out
}

// FreeOSMemory prompts the Go runtime to return unused heap memory to iOS.
func FreeOSMemory() {
	debug.FreeOSMemory()
}

func computeSyncProgress(blockHeight, headerHeight, assumeHeight int32, synced bool) float64 {
	if synced && headerHeight > 0 && blockHeight >= headerHeight {
		return 1.0
	}
	if headerHeight <= 0 {
		return 0.0
	}
	if assumeHeight > 0 {
		if blockHeight < assumeHeight {
			// Phase 1 (0% -> 50%): downloading headers up to AssumeUtreexo point.
			p := float64(headerHeight) / float64(assumeHeight)
			if p > 1.0 {
				p = 1.0
			}
			return 0.5 * p
		}
		// Phase 2 (50% -> 100%): validating blocks from AssumeUtreexo to tip.
		span := headerHeight - assumeHeight
		if span <= 0 {
			return 1.0
		}
		p := float64(blockHeight-assumeHeight) / float64(span)
		if p < 0 {
			p = 0
		}
		if p > 1.0 {
			p = 1.0
		}
		return 0.5 + 0.5*p
	}
	p := float64(blockHeight) / float64(headerHeight)
	if p < 0 {
		return 0
	}
	if p > 1.0 {
		return 1.0
	}
	return p
}
