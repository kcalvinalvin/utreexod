// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package electrum

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/utreexo/utreexod/btcutil"
	"github.com/utreexo/utreexod/wallet"
)

func startTestElectrumServer(t *testing.T) (*ElectrumServer, string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	wm, err := wallet.New(&wallet.Config{
		ChainParams: &chaincfg.RegressionNetParams,
		DataDir:     t.TempDir(),
	})
	if err != nil {
		_ = ln.Close()
		t.Fatalf("wallet.New failed: %v", err)
	}
	wm.Start()

	srv, err := New(&Config{
		Listeners:       []net.Listener{ln},
		ListenerTLS:     []bool{false},
		MaxClients:      10,
		WatchOnlyWallet: wm,
		Params:          &chaincfg.RegressionNetParams,
		MinRelayFee:     btcutil.Amount(1000),
	})
	if err != nil {
		wm.Stop()
		_ = ln.Close()
		t.Fatalf("electrum.New failed: %v", err)
	}
	srv.Start()

	t.Cleanup(func() {
		srv.Stop()
		wm.Stop()
	})

	addrs := srv.ListenAddrs()
	if len(addrs) != 1 {
		t.Fatalf("expected 1 listen addr, got %d", len(addrs))
	}
	return srv, addrs[0]
}

func TestElectrumSingleAndBatchJSONRPC(t *testing.T) {
	_, addr := startTestElectrumServer(t)

	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	reader := bufio.NewReader(conn)

	// 1. Single request: server.version
	if _, err := conn.Write([]byte(`{"jsonrpc":"2.0","method":"server.version","params":["bdk-swift","1.4"],"id":1}` + "\n")); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	var singleResp struct {
		Jsonrpc string   `json:"jsonrpc"`
		Result  []string `json:"result"`
		Error   any      `json:"error"`
		ID      int      `json:"id"`
	}
	if err := json.Unmarshal([]byte(line), &singleResp); err != nil {
		t.Fatalf("unmarshal single resp failed: %v (line=%q)", err, line)
	}
	if singleResp.Error != nil || singleResp.ID != 1 || len(singleResp.Result) != 2 || singleResp.Result[1] != "1.4" {
		t.Fatalf("unexpected server.version response: %+v", singleResp)
	}

	// 2. Batch JSON-RPC request (as sent by bdk_electrum / electrum-client)
	// Must return ONE JSON array on a single line.
	batchReq := `[{"jsonrpc":"2.0","method":"server.ping","params":[],"id":10},` +
		`{"jsonrpc":"2.0","method":"blockchain.scripthash.get_history","params":["0000000000000000000000000000000000000000000000000000000000000000"],"id":11},` +
		`{"jsonrpc":"2.0","method":"blockchain.estimatefee","params":["6"],"id":12},` +
		`{"jsonrpc":"2.0","method":"blockchain.transaction.get","params":["0000000000000000000000000000000000000000000000000000000000000000"],"id":13}]` + "\n"
	if _, err := conn.Write([]byte(batchReq)); err != nil {
		t.Fatalf("write batch failed: %v", err)
	}
	batchLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read batch failed: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(batchLine), "[") {
		t.Fatalf("expected JSON array batch response, got: %s", batchLine)
	}

	var batchResp []map[string]any
	if err := json.Unmarshal([]byte(batchLine), &batchResp); err != nil {
		t.Fatalf("unmarshal batch failed: %v (line=%q)", err, batchLine)
	}
	if len(batchResp) != 4 {
		t.Fatalf("expected 4 batch responses, got %d: %s", len(batchResp), batchLine)
	}

	// ping returns result: null with no error.
	if _, hasResult := batchResp[0]["result"]; !hasResult || batchResp[0]["result"] != nil {
		t.Fatalf("expected ping result:null, got %v", batchResp[0])
	}
	if _, hasErr := batchResp[0]["error"]; hasErr {
		t.Fatalf("expected no error on ping, got %v", batchResp[0])
	}

	// scripthash.get_history returns empty JSON array [].
	hist, ok := batchResp[1]["result"].([]any)
	if !ok || len(hist) != 0 {
		t.Fatalf("expected empty history array, got %#v", batchResp[1]["result"])
	}

	// estimatefee with string param "6" and nil FeeEstimator returns -1 (no error).
	if feeVal, ok := batchResp[2]["result"].(float64); !ok || feeVal != -1 {
		t.Fatalf("expected estimatefee -1, got %#v (resp=%v)", batchResp[2]["result"], batchResp[2])
	}

	// Missing transaction must return JSON-RPC error and omit "result".
	if _, hasErr := batchResp[3]["error"]; !hasErr {
		t.Fatalf("expected error for missing tx, got %v", batchResp[3])
	}
	if _, hasResult := batchResp[3]["result"]; hasResult {
		t.Fatalf("expected result omitted on error, got %v", batchResp[3])
	}

	// 3. Malformed JSON must not panic and must return JSON-RPC parse error.
	if _, err := conn.Write([]byte("not valid json\n")); err != nil {
		t.Fatalf("write invalid json failed: %v", err)
	}
	errLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read error resp failed: %v", err)
	}
	var errResp map[string]any
	if err := json.Unmarshal([]byte(errLine), &errResp); err != nil {
		t.Fatalf("unmarshal error resp failed: %v", err)
	}
	if _, hasErr := errResp["error"]; !hasErr {
		t.Fatalf("expected parse error response, got %v", errResp)
	}
}
