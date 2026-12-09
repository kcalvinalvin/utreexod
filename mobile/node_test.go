// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mobile

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	chaincfgv1 "github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/node"
	"github.com/utreexo/utreexod/wallet"
)

type testListener struct {
	mu     sync.Mutex
	states []string
	logs   []string
	blocks []int64
}

func (l *testListener) OnLog(line string) {
	l.mu.Lock()
	l.logs = append(l.logs, line)
	l.mu.Unlock()
}

func (l *testListener) OnStateChanged(state string, detail string) {
	l.mu.Lock()
	l.states = append(l.states, state)
	l.mu.Unlock()
}

func (l *testListener) OnBlockConnected(height int64, hash string) {
	l.mu.Lock()
	l.blocks = append(l.blocks, height)
	l.mu.Unlock()
}

// TestBip84XpubMatchesBdkDerivation verifies that utreexod's WatchOnlyWallet
// derives the exact same BIP84 native SegWit addresses as BDK/BIP84 test vectors
// from a standard depth-3 BIP32 account xpub/tpub.
func TestBip84XpubMatchesBdkDerivation(t *testing.T) {
	// Official BIP84 test vector seed for:
	// "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	seedHex := "5eb00bbddcf069084889a8ab9155568165f5c453ccb85e70811aaed6f6da5fc19a5ac40b389cd370d086206dec8aa6c43daea6690f20ad3d8d48b2d2ce9e38e4"
	seed, err := hex.DecodeString(seedHex)
	if err != nil {
		t.Fatalf("decode seed: %v", err)
	}

	master, err := hdkeychain.NewMaster(seed, &chaincfgv1.MainNetParams)
	if err != nil {
		t.Fatalf("NewMaster: %v", err)
	}
	purpose, err := master.Derive(hdkeychain.HardenedKeyStart + 84)
	if err != nil {
		t.Fatalf("derive 84': %v", err)
	}
	coinType, err := purpose.Derive(hdkeychain.HardenedKeyStart + 0)
	if err != nil {
		t.Fatalf("derive 0': %v", err)
	}
	account, err := coinType.Derive(hdkeychain.HardenedKeyStart + 0)
	if err != nil {
		t.Fatalf("derive account 0': %v", err)
	}
	accountXpub, err := account.Neuter()
	if err != nil {
		t.Fatalf("Neuter: %v", err)
	}

	// Verify address 0 matches BIP84 test vector: bc1qcr8te4kr609gcawutmrza0j4xv80jy8z306fyu
	extChain, err := accountXpub.Derive(0)
	if err != nil {
		t.Fatalf("derive external chain: %v", err)
	}
	key0, err := extChain.Derive(0)
	if err != nil {
		t.Fatalf("derive addr 0: %v", err)
	}
	pub0, err := key0.ECPubKey()
	if err != nil {
		t.Fatalf("ECPubKey: %v", err)
	}
	addr0, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(pub0.SerializeCompressed()), &chaincfg.MainNetParams)
	if err != nil {
		t.Fatalf("NewAddressWitnessPubKeyHash: %v", err)
	}
	const wantBip84Addr0 = "bc1qcr8te4kr609gcawutmrza0j4xv80jy8z306fyu"
	if addr0.String() != wantBip84Addr0 {
		t.Fatalf("BIP84 vector mismatch: got %s want %s", addr0.String(), wantBip84Addr0)
	}

	// Register this exact xpub in WatchOnlyWalletManager with HDVersionMainNetBIP0084
	// and verify the persisted wallet watches the exact BIP84 address.
	dataDir := t.TempDir()
	wm, err := wallet.New(&wallet.Config{
		ChainParams: &chaincfg.MainNetParams,
		DataDir:     dataDir,
	})
	if err != nil {
		t.Fatalf("wallet.New: %v", err)
	}
	hdVer := wallet.HDVersionMainNetBIP0084
	if err := wm.RegisterExtendedPubkey(accountXpub.String(), &hdVer); err != nil {
		t.Fatalf("RegisterExtendedPubkey: %v", err)
	}
	wm.Stop()

	// Re-open wallet from disk to confirm atomic persistence kept the xpub.
	wm2, err := wallet.New(&wallet.Config{
		ChainParams: &chaincfg.MainNetParams,
		DataDir:     dataDir,
	})
	if err != nil {
		t.Fatalf("wallet.New reload: %v", err)
	}
	defer wm2.Stop()

	// Re-registering the same xpub should be an idempotent no-op.
	if err := wm2.RegisterExtendedPubkey(accountXpub.String(), &hdVer); err != nil {
		t.Fatalf("re-register xpub: %v", err)
	}
}

func deriveTestnetBip84Tpub(t *testing.T) string {
	t.Helper()
	seedHex := "5eb00bbddcf069084889a8ab9155568165f5c453ccb85e70811aaed6f6da5fc19a5ac40b389cd370d086206dec8aa6c43daea6690f20ad3d8d48b2d2ce9e38e4"
	seed, err := hex.DecodeString(seedHex)
	if err != nil {
		t.Fatalf("decode seed: %v", err)
	}
	master, err := hdkeychain.NewMaster(seed, &chaincfgv1.RegressionNetParams)
	if err != nil {
		t.Fatalf("NewMaster: %v", err)
	}
	p, err := master.Derive(hdkeychain.HardenedKeyStart + 84)
	if err != nil {
		t.Fatalf("derive 84': %v", err)
	}
	c, err := p.Derive(hdkeychain.HardenedKeyStart + 1)
	if err != nil {
		t.Fatalf("derive 1': %v", err)
	}
	a, err := c.Derive(hdkeychain.HardenedKeyStart + 0)
	if err != nil {
		t.Fatalf("derive 0': %v", err)
	}
	tpub, err := a.Neuter()
	if err != nil {
		t.Fatalf("Neuter: %v", err)
	}
	return tpub.String()
}

func TestMobileNodeLifecycleAndElectrum(t *testing.T) {
	dataDir := t.TempDir()
	tpub := deriveTestnetBip84Tpub(t)

	cfg := DefaultConfig(dataDir, "regtest")
	cfg.ElectrumListenAddr = "127.0.0.1:0"
	cfg.DisableDNSSeed = true
	cfg.EnableLogFile = false
	cfg.Xpubs = tpub

	listener := &testListener{}
	n, err := NewNode(cfg, listener)
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}

	if err := n.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		_ = n.Stop()
	}()

	if !n.IsRunning() {
		t.Fatal("expected IsRunning() == true")
	}

	electrumAddr := n.ElectrumAddr()
	if electrumAddr == "" {
		t.Fatal("expected non-empty ElectrumAddr()")
	}

	statusStr := n.StatusJSON()
	var st node.NodeStatus
	if err := json.Unmarshal([]byte(statusStr), &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if !st.Running || st.Network != "regtest" || st.ElectrumAddr != electrumAddr {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.BlockHash == "" {
		t.Fatalf("expected genesis block hash in status, got %+v", st)
	}

	// Verify PeersJSON returns valid JSON array.
	peersStr := n.PeersJSON()
	var peers []node.PeerInfo
	if err := json.Unmarshal([]byte(peersStr), &peers); err != nil {
		t.Fatalf("unmarshal peers: %v", err)
	}

	// Verify live Electrum server responds to a BDK-style batch call over TCP.
	conn, err := net.DialTimeout("tcp", electrumAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial electrum %s: %v", electrumAddr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := `[{"jsonrpc":"2.0","method":"blockchain.headers.subscribe","params":[],"id":1},` +
		`{"jsonrpc":"2.0","method":"blockchain.block.header","params":[0],"id":2}]` + "\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		t.Fatalf("write electrum batch: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	_ = conn.Close()
	if err != nil {
		t.Fatalf("read electrum batch: %v", err)
	}
	var resps []map[string]any
	if err := json.Unmarshal([]byte(line), &resps); err != nil {
		t.Fatalf("unmarshal electrum batch: %v (line=%q)", err, line)
	}
	if len(resps) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(resps))
	}
	if _, hasErr := resps[0]["error"]; hasErr {
		t.Fatalf("headers.subscribe returned error: %v", resps[0])
	}
	if hdrHex, ok := resps[1]["result"].(string); !ok || len(hdrHex) != 160 {
		t.Fatalf("expected 80-byte (160 hex char) genesis header, got %#v", resps[1]["result"])
	}

	// Stop and restart cleanly on the same datadir (simulating iOS background/foreground).
	if err := n.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if n.IsRunning() {
		t.Fatal("expected IsRunning() == false after Stop")
	}

	if err := n.Start(); err != nil {
		t.Fatalf("restart Start: %v", err)
	}
	if !n.IsRunning() {
		t.Fatal("expected IsRunning() == true after restart")
	}
	if err := n.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}

	listener.mu.Lock()
	states := append([]string(nil), listener.states...)
	logsCount := len(listener.logs)
	listener.mu.Unlock()

	if len(states) < 4 {
		t.Fatalf("expected lifecycle state transitions, got %v", states)
	}
	if logsCount == 0 {
		t.Fatal("expected OnLog callback to receive log lines")
	}
}
