// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package mobile provides a gomobile-compatible API for embedding a utreexod
// Utreexo Compact State Node (CSN) with AssumeUtreexo and a personal Electrum
// server inside iOS and Android applications.
//
// Build an iOS xcframework on macOS with:
//
//	gomobile bind -target=ios -o Utreexod.xcframework -prefix=Utreexod github.com/utreexo/utreexod/mobile
package mobile

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/utreexo/utreexod/node"
)

// EventListener receives asynchronous notifications from the embedded node.
// Methods may be called on background Go threads; iOS callers should dispatch
// UI updates onto the main queue.
type EventListener interface {
	OnLog(line string)
	OnStateChanged(state string, detail string)
	OnBlockConnected(height int64, hash string)
}

// Config holds startup options for the embedded mobile node. All field types
// are restricted to primitives supported by gomobile bind.
type Config struct {
	// DataDir is the app-sandbox directory where blockchain and wallet state
	// are persisted (e.g., iOS Application Support directory).
	DataDir string

	// Network selects the Bitcoin network: "mainnet", "signet", "testnet", or "regtest".
	Network string

	// ElectrumListenAddr is the loopback address for the local personal Electrum
	// server (e.g., "127.0.0.1:50001" or "127.0.0.1:0" for an ephemeral port).
	ElectrumListenAddr string

	// PruneMiB is the target block storage size in MiB (minimum 550; 0 disables pruning).
	PruneMiB int64

	// MaxPeers caps concurrent P2P connections to conserve mobile battery and RAM.
	MaxPeers int

	// MemoryLimitMiB sets Go's soft memory limit (GOMEMLIMIT) in MiB.
	MemoryLimitMiB int64

	// AssumeUtreexo starts from the built-in AssumeUtreexo snapshot for fast sync.
	AssumeUtreexo bool

	// DisableDNSSeed disables DNS peer discovery (useful for regtest or pinned peers).
	DisableDNSSeed bool

	// LogLevel sets the btclog level ("trace", "debug", "info", "warn", "error", "critical").
	LogLevel string

	// AddPeers is an optional comma-separated list of peers to connect to on startup.
	AddPeers string

	// ConnectPeers is an optional comma-separated list of exclusive peers to connect to.
	ConnectPeers string

	// Xpubs is an optional newline- or comma-separated list of BIP84 account
	// extended public keys (xpub/tpub) to pre-register with the watch-only wallet
	// before block sync begins.
	Xpubs string

	// WatchAddresses is an optional newline- or comma-separated list of Bitcoin
	// addresses to pre-register with the watch-only wallet.
	WatchAddresses string

	// EnableLogFile writes rotating logs into DataDir/logs when true.
	EnableLogFile bool
}

// DefaultConfig returns mobile-tuned defaults for the given sandbox directory
// and network ("mainnet", "signet", "testnet", or "regtest").
func DefaultConfig(dataDir string, network string) *Config {
	prune := int64(550)
	assume := true
	if strings.EqualFold(strings.TrimSpace(network), "regtest") {
		prune = 0
		assume = false
	}
	return &Config{
		DataDir:            dataDir,
		Network:            network,
		ElectrumListenAddr: "127.0.0.1:50001",
		PruneMiB:           prune,
		MaxPeers:           8,
		MemoryLimitMiB:     384,
		AssumeUtreexo:      assume,
		DisableDNSSeed:     false,
		LogLevel:           "info",
		EnableLogFile:      true,
	}
}

// Version returns the embedded utreexod version string.
func Version() string {
	return node.Version()
}

// FreeOSMemory prompts the Go runtime to release unused heap memory back to the OS.
func FreeOSMemory() {
	node.FreeOSMemory()
}

// Node wraps an embedded utreexod instance for iOS/Android callers.
type Node struct {
	mu       sync.RWMutex
	cfg      Config
	listener EventListener
	embedded *node.EmbeddedNode
}

// NewNode creates a new Node handle without starting it yet. Call Start to
// open the database, connect to Utreexo peers, and start the Electrum server.
func NewNode(cfg *Config, listener EventListener) (*Node, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, errors.New("config.DataDir must not be empty")
	}
	return &Node{
		cfg:      *cfg,
		listener: listener,
	}, nil
}

// Start launches the embedded utreexod node and local Electrum server.
func (n *Node) Start() error {
	n.mu.Lock()
	if n.embedded != nil && n.embedded.IsRunning() {
		n.mu.Unlock()
		return errors.New("node is already running")
	}
	cfg := n.cfg
	listener := n.listener
	n.mu.Unlock()

	var onLog func(string)
	var onState func(string, string)
	var onBlock func(int32, string)
	if listener != nil {
		onLog = func(line string) { listener.OnLog(line) }
		onState = func(state, detail string) { listener.OnStateChanged(state, detail) }
		onBlock = func(height int32, hash string) { listener.OnBlockConnected(int64(height), hash) }
	}

	prune := uint64(0)
	if cfg.PruneMiB > 0 {
		prune = uint64(cfg.PruneMiB)
	}

	ec := node.EmbeddedConfig{
		DataDir:            cfg.DataDir,
		Network:            cfg.Network,
		ElectrumListenAddr: cfg.ElectrumListenAddr,
		PruneMiB:           prune,
		MaxPeers:           cfg.MaxPeers,
		MemoryLimitMiB:     cfg.MemoryLimitMiB,
		AssumeUtreexo:      cfg.AssumeUtreexo,
		DisableDNSSeed:     cfg.DisableDNSSeed,
		AddPeers:           splitList(cfg.AddPeers),
		ConnectPeers:       splitList(cfg.ConnectPeers),
		Bip84Xpubs:         splitList(cfg.Xpubs),
		WatchAddresses:     splitList(cfg.WatchAddresses),
		LogLevel:           cfg.LogLevel,
		EnableLogFile:      cfg.EnableLogFile,
		OnLog:              onLog,
		OnStateChanged:     onState,
		OnBlockConnected:   onBlock,
	}

	emb, err := node.StartEmbedded(ec)
	if err != nil {
		return err
	}

	n.mu.Lock()
	n.embedded = emb
	n.mu.Unlock()
	return nil
}

// Stop gracefully shuts down the node and flushes all databases to disk.
func (n *Node) Stop() error {
	n.mu.Lock()
	emb := n.embedded
	n.embedded = nil
	n.mu.Unlock()

	if emb == nil {
		return nil
	}
	return emb.Stop()
}

// IsRunning reports whether the node is currently active.
func (n *Node) IsRunning() bool {
	n.mu.RLock()
	emb := n.embedded
	n.mu.RUnlock()
	return emb != nil && emb.IsRunning()
}

// ElectrumAddr returns the bound loopback TCP address (host:port) of the local
// personal Electrum server, or empty string if stopped.
func (n *Node) ElectrumAddr() string {
	n.mu.RLock()
	emb := n.embedded
	n.mu.RUnlock()
	if emb == nil {
		return ""
	}
	return emb.ElectrumAddr()
}

// BroadcastResult holds the result of a transaction broadcast. Returning a
// pointer type ensures gobind emits a nullable Objective-C return value that
// bridges cleanly to a Swift throwing method.
type BroadcastResult struct {
	TxID string
}

// StatusJSON returns the current node status serialized as JSON.
func (n *Node) StatusJSON() string {
	n.mu.RLock()
	emb := n.embedded
	n.mu.RUnlock()

	var st node.NodeStatus
	if emb != nil {
		st = emb.Status()
	} else {
		st = node.NodeStatus{
			Running: false,
			State:   "stopped",
			Network: n.cfg.Network,
			Version: node.Version(),
			Roots:   []string{},
		}
	}
	b, err := json.Marshal(st)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// PeersJSON returns the list of connected peers serialized as a JSON array.
func (n *Node) PeersJSON() string {
	n.mu.RLock()
	emb := n.embedded
	n.mu.RUnlock()

	peers := []node.PeerInfo{}
	if emb != nil {
		peers = emb.Peers()
	}
	b, err := json.Marshal(peers)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// RegisterBip84Xpub registers a BIP84 account extended public key (xpub/tpub)
// so utreexod watches its receive and change addresses and maintains Utreexo proofs.
func (n *Node) RegisterBip84Xpub(xpub string) error {
	n.mu.RLock()
	emb := n.embedded
	n.mu.RUnlock()
	if emb == nil {
		return errors.New("node is not running")
	}
	return emb.RegisterBip84Xpub(xpub)
}

// RegisterAddress registers a single Bitcoin address with the watch-only wallet.
func (n *Node) RegisterAddress(address string) error {
	n.mu.RLock()
	emb := n.embedded
	n.mu.RUnlock()
	if emb == nil {
		return errors.New("node is not running")
	}
	return emb.RegisterAddress(address)
}

// BroadcastTxHex proves, validates, and broadcasts a raw hex-encoded Bitcoin
// transaction through utreexod, returning the txid.
func (n *Node) BroadcastTxHex(rawTxHex string) (*BroadcastResult, error) {
	n.mu.RLock()
	emb := n.embedded
	n.mu.RUnlock()
	if emb == nil {
		return nil, errors.New("node is not running")
	}
	txid, err := emb.BroadcastTxHex(rawTxHex)
	if err != nil {
		return nil, err
	}
	return &BroadcastResult{TxID: txid}, nil
}

// RecentLogs returns up to limit recent log lines separated by newlines.
func (n *Node) RecentLogs(limit int) string {
	return strings.Join(node.RecentLogs(limit), "\n")
}

func splitList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ';'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}
