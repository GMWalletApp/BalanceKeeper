package balancekeeper

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/tidwall/gjson"
)

func wordAddress(a string) string { return "0x" + strings.Repeat("0", 24) + a[2:] }
func addressFor(i int) string     { return fmt.Sprintf("0x%040x", i) }
func dbService(t *testing.T, n Network) *Service {
	t.Helper()
	s, e := openService(Config{Database: filepath.Join(t.TempDir(), "balances.db"), Token: "test", Networks: map[string]Network{"base": n}})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.db.Close() })
	return s
}
func registerActive(t *testing.T, s *Service, a string) int64 {
	t.Helper()
	var id int64
	err := s.db.QueryRow("INSERT INTO watches(network,address,initial,start,status) VALUES('base',?,'{}',9,'active') RETURNING id", a).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func drain(t *testing.T, fn func(context.Context) (bool, error)) {
	t.Helper()
	for range 300 {
		work, e := fn(t.Context())
		if e != nil {
			t.Fatal(e)
		}
		if !work {
			return
		}
	}
	t.Fatal("queue did not drain")
}

func TestPartialDeliveryBundledSwapAndDelegatedExecution(t *testing.T) {
	// A bundler pays gas, two accounts execute, an output token has never
	// been registered, and a freshly created contract changes a balance silently.
	key, e := crypto.GenerateKey()
	if e != nil {
		t.Fatal(e)
	}
	authority := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	delegate, router, paymaster := addressFor(31), addressFor(32), addressFor(33)
	input, output, silent, nft, known := addressFor(41), addressFor(42), addressFor(43), addressFor(44), addressFor(45)
	failed := addressFor(46)
	secondAccount, mintRecipient := addressFor(47), addressFor(48)
	auth, e := types.SignSetCode(key, types.SetCodeAuthorization{Address: common.HexToAddress(delegate)})
	if e != nil {
		t.Fatal(e)
	}
	hash, block := "0x"+strings.Repeat("a", 64), "0x"+strings.Repeat("b", 64)
	transfer := func(contract, from, to string) M {
		return M{"address": contract, "topics": []string{"0x" + transferTopic, wordAddress(from), wordAddress(to)}, "data": fmt.Sprintf("0x%064x", 7)}
	}
	logs := []M{{"address": router, "topics": []string{userOpTopic, block, wordAddress(secondAccount), wordAddress(paymaster)}, "data": "0x" + strings.Repeat("0", 256)}, transfer(input, walletA, router), transfer(output, router, walletA), transfer(output, router, walletA),
		{"address": router, "topics": []string{userOpTopic, hash, wordAddress(walletB), wordAddress(paymaster)}, "data": "0x" + strings.Repeat("0", 256)}}
	tx := M{"hash": hash, "from": addressFor(30), "to": router, "value": "0x0", "blockNumber": "0xa", "blockHash": block, "type": "0x4", "authorizationList": []types.SetCodeAuthorization{auth}}
	receipt := M{"transactionHash": hash, "blockHash": block, "blockNumber": "0xa", "logs": logs, "status": "0x1"}
	trace := M{"type": "CALL", "from": addressFor(30), "to": router, "calls": []M{
		{"type": "CALL", "from": router, "to": authority, "calls": []M{
			{"type": "DELEGATECALL", "from": authority, "to": delegate, "calls": []M{{"type": "CREATE2", "from": authority, "to": silent}, {"type": "CALL", "from": authority, "to": silent, "input": "0x40c10f19" + wordAddress(mintRecipient)[2:] + fmt.Sprintf("%064x", 17)}}}}},
		{"type": "CALL", "from": router, "to": nft, "input": "0x23b872dd" + wordAddress(walletA)[2:] + wordAddress(walletB)[2:] + fmt.Sprintf("%064x", 1)},
		{"type": "CALL", "from": router, "to": failed, "error": "execution reverted"}}}
	var ready atomic.Bool
	amounts := map[string]int{output: 25, input: 0, silent: 17, known: 18, nft: 1}
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		req := gjson.ParseBytes(b)
		var v any
		switch req.Get("method").Str {
		case "eth_getTransactionByHash":
			v = tx
		case "eth_getTransactionReceipt":
			v = receipt
		case "debug_traceTransaction":
			if !ready.Load() {
				http.Error(w, "busy", 503)
				return
			}
			v = trace
		case "eth_chainId":
			v = "0x2105"
		case "eth_blockNumber":
			v = "0xb"
		case "eth_getBlockByNumber":
			v = M{"number": req.Get("params.0").Str, "hash": block, "timestamp": "0x10"}
		case "eth_call":
			to, data := req.Get("params.0.to").Str, req.Get("params.0.data").Str
			switch data[:10] {
			case "0x70a08231":
				amt := amounts[to]
				if to == silent && !strings.HasSuffix(data, walletA[2:]) && !strings.HasSuffix(data, mintRecipient[2:]) {
					amt = 0
				}
				if to == failed {
					t.Error("probed reverted frame")
				}
				v = fmt.Sprintf("0x%064x", amt)
			case "0x01ffc9a7":
				if to == nft {
					v = fmt.Sprintf("0x%064x", 1)
				} else {
					v = "0x"
				}
			case "0xdd62ed3e", "0x18160ddd":
				v = fmt.Sprintf("0x%064x", 0)
			case "0x313ce567":
				v = "0x12"
			case "0x95d89b41":
				v = "0x"
			default:
				t.Errorf("unknown eth_call %s", data)
			}
		default:
			t.Errorf("unexpected method %s", req.Raw)
		}
		json.NewEncoder(w).Encode(M{"id": 1, "jsonrpc": "2.0", "result": v})
	}))
	defer mock.Close()
	s := dbService(t, Network{RPC: mock.URL})
	// The delegated signer is present in authorizationList independently of
	// whether the optional trace endpoint is available.
	for _, a := range []string{walletA, walletB, authority, paymaster, secondAccount} {
		id := registerActive(t, s, a)
		if _, e := s.db.Exec("INSERT INTO assets(watch,token,name,amount) VALUES(?,?,?,'0')", id, known, "known"); e != nil {
			t.Fatal(e)
		}
	}
	registerActive(t, s, mintRecipient)
	event := compact(M{"id": 10, "activity": M{"network": "base", "tx_id": hash, "height": 10, "addresses": []string{walletA}, "data": M{"transaction": tx, "receipt": M{"logs": logs[:1]}, "trace": M{"type": "CALL", "from": walletA, "to": failed}}}})
	if _, e := s.db.Exec("INSERT INTO inbox(source,identity,digest,network,payload,ceiling) VALUES('chainscanner','fixture','fixture','base',?,6)", event); e != nil {
		t.Fatal(e)
	}
	if _, e := s.nextInbox(t.Context()); e == nil {
		t.Fatal("temporary trace failure was lost")
	}
	var probes int
	if err := s.db.QueryRow("SELECT count(*) FROM evm_probes WHERE token=?", failed).Scan(&probes); err != nil || probes != 0 {
		t.Fatal("used a trace from the notification", probes, err)
	}
	drain(t, s.nextJob)
	balances := func(a string) gjson.Result {
		return post(t, s, "/v1/balances/query", []M{{"network": "base", "address": a}}, 200).Get("results.0.balances")
	}
	if balances(walletA).Get(output).Str != "25" {
		t.Fatal("full receipt not applied during trace outage")
	}
	for _, a := range []string{walletA, walletB, authority, paymaster, secondAccount} {
		if balances(a).Get(known).Str != "18" {
			t.Fatalf("missed prior zero token for %s", a)
		}
	}
	ready.Store(true)
	if _, e := s.db.Exec("UPDATE inbox SET due=0"); e != nil {
		t.Fatal(e)
	}
	step(t, s.nextInbox)
	drain(t, s.nextProbe)
	drain(t, s.nextJob)
	if balances(walletA).Get(silent).Str != "17" || balances(walletA).Get(nft).Exists() || balances(mintRecipient).Get(silent).Str != "17" {
		t.Fatal(balances(walletA))
	}
	var snapshots, done int
	if e := s.db.QueryRow("SELECT count(*) FROM snapshots WHERE token=? AND watch=1", output).Scan(&snapshots); e != nil || snapshots != 1 {
		t.Fatal("transfer duplicated", snapshots, e)
	}
	if e := s.db.QueryRow("SELECT done FROM inbox").Scan(&done); e != nil || done != 1 {
		t.Fatal(done, e)
	}
}

func TestOwnerInventoryPaginationAndRetry(t *testing.T) {
	var second atomic.Bool
	token := addressFor(88)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		req := gjson.ParseBytes(b)
		var res any
		switch req.Get("method").Str {
		case "eth_chainId":
			res = "0x2105"
		case "alchemy_getTokenBalances":
			if req.Get("params.2.pageKey").Str == "" {
				res = M{"address": walletA, "tokenBalances": []M{}, "pageKey": "p2"}
			} else {
				if !second.Load() {
					http.Error(w, "retry", 503)
					return
				}
				res = M{"address": walletA, "tokenBalances": []M{{"contractAddress": token, "tokenBalance": "0x99"}}}
			}
		default:
			t.Error(req)
		}
		json.NewEncoder(w).Encode(M{"id": 1, "result": res})
	}))
	defer server.Close()
	s := dbService(t, Network{InventoryRPC: server.URL})
	registerActive(t, s, walletA)
	if _, err := s.nextInventory(t.Context(), "base"); err == nil {
		t.Fatal("partial inventory accepted")
	}
	second.Store(true)
	if _, err := s.db.Exec("UPDATE watches SET discovery_due=0"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.nextInventory(t.Context(), "base"); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := s.db.QueryRow("SELECT token FROM jobs WHERE source='reconcile'").Scan(&got); err != nil || got != token {
		t.Fatal(got, err)
	}
	if len(post(t, s, "/v1/balances/query", []M{{"network": "base", "address": walletA}}, 200).Get("results.0.balances").Map()) != 0 {
		t.Fatal("unverified index balance exposed")
	}
}

func TestRejectPartialOrWrongCanonicalReceipt(t *testing.T) {
	block, hash := "0x"+strings.Repeat("a", 64), "0x"+strings.Repeat("b", 64)
	for _, wrong := range []string{"hash", "height", "logs", "malformedLog", "fork"} {
		t.Run(wrong, func(t *testing.T) {
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				method := gjson.GetBytes(raw, "method").Str
				var res any
				switch method {
				case "eth_getTransactionByHash":
					res = M{"hash": hash, "blockNumber": "0xa", "blockHash": block, "from": walletB}
				case "eth_getTransactionReceipt":
					receipt := M{"transactionHash": hash, "blockNumber": "0xa", "blockHash": block, "logs": []M{}, "status": "0x0"}
					switch wrong {
					case "hash":
						receipt["transactionHash"] = block
					case "height":
						receipt["blockNumber"] = "0xb"
					case "logs":
						receipt["logs"] = nil
					case "malformedLog":
						receipt["logs"] = []M{{"address": walletA, "topics": []string{"0x01"}, "data": "0x"}}
					}
					res = receipt
				case "eth_getBlockByNumber":
					res = M{"number": "0xa", "hash": hash, "timestamp": "0xf"}
				default:
					t.Error(method)
				}
				json.NewEncoder(w).Encode(M{"id": 1, "result": res})
			}))
			defer mock.Close()
			s := dbService(t, Network{RPC: mock.URL})
			if _, e := s.evmEvidence(t.Context(), "base", evidence{hash: hash, height: 10}, true); e == nil {
				t.Fatal("accepted incomplete or mismatched receipt")
			}
		})
	}
}
func TestSolanaPartialNotificationFetchesClosedAndNewMints(t *testing.T) {
	// A swap closes one token account and creates another. Both mints must
	// survive even when the notification omits all token balances.
	a := splProgram
	signature := strings.Repeat("1", 64)
	tx := M{"slot": 12, "transaction": M{"signatures": []string{signature}, "message": M{"accountKeys": []string{a}}}, "meta": M{
		"preBalances": []int{10}, "postBalances": []int{9},
		"preTokenBalances":  []M{{"accountIndex": 2, "owner": a, "mint": splProgram, "uiTokenAmount": M{"amount": "15"}}},
		"postTokenBalances": []M{{"accountIndex": 3, "owner": a, "mint": token2022, "uiTokenAmount": M{"amount": "8"}}},
	}}
	var attempts atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		req := gjson.ParseBytes(b)
		if req.Get("method").Str != "getTransaction" || req.Get("params.1.commitment").Str != "finalized" {
			t.Error(req)
		}
		switch attempts.Add(1) {
		case 1:
			http.Error(w, "node unavailable", http.StatusServiceUnavailable)
		case 2:
			json.NewEncoder(w).Encode(M{"id": 1, "result": M{"slot": 12}})
		default:
			json.NewEncoder(w).Encode(M{"id": 1, "result": tx})
		}
	}))
	defer mock.Close()
	s := Service{cfg: Config{Scanner: mock.URL + "/scanner", Networks: map[string]Network{"solana": {RPC: mock.URL}}}, http: mock.Client()}
	p := gjson.Parse(compact(M{"activity": M{"tx_id": signature, "height": 12, "data": M{"meta": M{}}}}))
	for range 2 {
		if _, err := s.evidence(t.Context(), "solana", "chainscanner", p); err == nil {
			t.Fatal("accepted unavailable or incomplete transaction")
		}
	}
	ev, e := s.evidence(t.Context(), "solana", "chainscanner", p)
	if e != nil {
		t.Fatal(e)
	}
	seen := parseSolana("solana", ev.data)[a]
	for _, tkn := range []string{"native", splProgram, token2022} {
		if !seen[tkn] {
			t.Fatal(tkn, seen)
		}
	}
}

func mockEVMTxRPC(t *testing.T, tx, receipt, trace M, block string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		req := gjson.ParseBytes(b)
		var res any
		switch req.Get("method").Str {
		case "eth_chainId":
			res = "0x2105"
		case "eth_blockNumber":
			res = tx["blockNumber"]
		case "eth_getTransactionByHash":
			res = tx
		case "eth_getTransactionReceipt":
			res = receipt
		case "debug_traceTransaction":
			if trace == nil {
				json.NewEncoder(w).Encode(M{"id": 1, "jsonrpc": "2.0", "error": M{"code": -32601, "message": "method not supported"}})
				return
			}
			res = trace
		case "eth_getBlockByNumber":
			res = M{"number": req.Get("params.0").Str, "hash": block, "timestamp": "0x67b00000"}
		case "eth_getBalance":
			res = "0x5"
		case "eth_call":
			data := req.Get("params.0.data").Str
			switch {
			case strings.HasPrefix(data, "0x313ce567"):
				res = "0x12"
			case strings.HasPrefix(data, "0x95d89b41"):
				res = "0x"
			default:
				res = fmt.Sprintf("0x%064x", 42)
			}
		default:
			t.Errorf("unexpected RPC %s", req.Raw)
		}
		json.NewEncoder(w).Encode(M{"id": 1, "jsonrpc": "2.0", "result": res})
	}))
}

func TestEVMMultiLogProbeAndJobAmplificationBounded(t *testing.T) {
	// Deterministic mainnet-shaped fixture: 18 watched addresses and a single
	// 64-log transaction spanning 32 contracts (block 26723748). Prior to the
	// ADV-22 fix, this shape produced ~49 jobs and ~546 evm_probes.
	const numWatches = 18
	watches := make([]string, numWatches)
	for i := range numWatches {
		watches[i] = addressFor(0x1000 + i)
	}
	knownUSDC := addressFor(0x2000)
	router := addressFor(0x3000)
	transferTokens := make([]string, 10)
	for i := range transferTokens {
		transferTokens[i] = addressFor(0x4000 + i)
	}
	nonTransferContracts := make([]string, 21)
	for i := range nonTransferContracts {
		nonTransferContracts[i] = addressFor(0x5000 + i)
	}

	hash := "0x9152b6f1a87a57cee9dc81a6f3c5340f4bb3b1cd0e7ccaf2529621bd44d1b2c8"
	block := "0x" + strings.Repeat("c", 64)
	const blockNum = 26723748
	blockHex := fmt.Sprintf("0x%x", blockNum)
	transferLog := func(contract, from, to string) M {
		return M{
			"address": contract,
			"topics":  []string{"0x" + transferTopic, wordAddress(from), wordAddress(to)},
			"data":    fmt.Sprintf("0x%064x", 100),
		}
	}
	genericTopic := "0x" + strings.Repeat("d", 64)

	logs := make([]M, 0, 64)
	// 13 direct ERC-20 Transfer logs hitting watches[0..5] across 10 token contracts.
	type expectedJob struct {
		watchIdx int
		token    string
	}
	expectedDirect := []expectedJob{{0, "native"}, {0, knownUSDC}}
	logs = append(logs,
		transferLog(knownUSDC, watches[0], router),
		transferLog(transferTokens[0], router, watches[0]),
		transferLog(transferTokens[1], router, watches[0]),
	)
	expectedDirect = append(expectedDirect, expectedJob{0, transferTokens[0]}, expectedJob{0, transferTokens[1]})
	for i := 1; i <= 5; i++ {
		t1 := transferTokens[(i*2-2)%len(transferTokens)]
		t2 := transferTokens[(i*2-1)%len(transferTokens)]
		logs = append(logs,
			transferLog(t1, router, watches[i]),
			transferLog(t2, router, watches[i]),
		)
		expectedDirect = append(expectedDirect, expectedJob{i, t1}, expectedJob{i, t2})
	}
	// Remaining 51 logs are non-Transfer logs across 21 contracts whose topics
	// and ABI data words touch all 18 watched addresses.
	for i := 0; len(logs) < 64; i++ {
		contract := nonTransferContracts[i%len(nonTransferContracts)]
		wA := watches[i%numWatches]
		wB := watches[(i+7)%numWatches]
		logs = append(logs, M{
			"address": contract,
			"topics":  []string{genericTopic, wordAddress(wA)},
			"data":    "0x" + wordAddress(wB)[2:] + fmt.Sprintf("%064x", i+1),
		})
	}
	if len(logs) != 64 {
		t.Fatalf("expected 64 logs, got %d", len(logs))
	}

	tx := M{"hash": hash, "from": watches[0], "to": router, "value": "0x0", "blockNumber": blockHex, "blockHash": block}
	receipt := M{"transactionHash": hash, "blockHash": block, "blockNumber": blockHex, "logs": logs, "status": "0x1"}
	mock := mockEVMTxRPC(t, tx, receipt, nil, block)
	defer mock.Close()

	s := dbService(t, Network{RPC: mock.URL})
	watchIDs := make([]int64, numWatches)
	for i, addr := range watches {
		id := registerActive(t, s, addr)
		watchIDs[i] = id
		if _, err := s.db.Exec("INSERT INTO assets(watch,token,name,amount) VALUES(?,'native','ETH','1000'),(?,?,'USDC','500')", id, id, knownUSDC); err != nil {
			t.Fatal(err)
		}
	}

	payload := compact(M{"id": 1, "activity": M{"network": "base", "tx_id": hash, "height": 26723748, "addresses": []string{watches[0]}}})
	if _, err := s.db.Exec("INSERT INTO inbox(source,identity,digest,network,payload,ceiling) VALUES('chainscanner','adv22-mainnet-shape','d1','base',?,?)", payload, watchIDs[numWatches-1]); err != nil {
		t.Fatal(err)
	}
	step(t, s.nextInbox)

	var jobCount, probeCount int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs").Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM evm_probes").Scan(&probeCount); err != nil {
		t.Fatal(err)
	}
	t.Logf("18 watches x 64 logs -> jobs=%d (cap %d, baseline 49), evm_probes=%d (cap %d, baseline 546)", jobCount, maxEVMJobsPerTx, probeCount, maxEVMProbesPerTx)
	if jobCount == 0 || jobCount > maxEVMJobsPerTx || jobCount >= 49 {
		t.Fatalf("jobs not bounded below baseline 49: got %d (cap %d)", jobCount, maxEVMJobsPerTx)
	}
	if probeCount == 0 || probeCount > maxEVMProbesPerTx || probeCount >= 546 {
		t.Fatalf("evm_probes not bounded below baseline 546: got %d (cap %d)", probeCount, maxEVMProbesPerTx)
	}
	var maxPerWatch int
	if err := s.db.QueryRow("SELECT coalesce(max(c),0) FROM (SELECT count(*) AS c FROM evm_probes GROUP BY watch)").Scan(&maxPerWatch); err != nil {
		t.Fatal(err)
	}
	if maxPerWatch > maxEVMProbesPerWatch {
		t.Fatalf("per-watch evm_probes exceeded cap: got %d (cap %d)", maxPerWatch, maxEVMProbesPerWatch)
	}
	// Every genuinely hit wallet's direct native/Transfer monitoring must remain intact.
	for _, want := range expectedDirect {
		var exists bool
		if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM jobs WHERE watch=? AND token=?)", watchIDs[want.watchIdx], want.token).Scan(&exists); err != nil || !exists {
			t.Fatalf("missing required direct job for watch[%d] token %s (err=%v)", want.watchIdx, want.token, err)
		}
	}
	// Transfer-only contracts must not be cross-probed against unrelated watches.
	var transferProbes int
	if err := s.db.QueryRow("SELECT count(*) FROM evm_probes WHERE token=?", transferTokens[0]).Scan(&transferProbes); err != nil || transferProbes != 0 {
		t.Fatalf("Transfer-only contract should not generate unrelated evm_probes: got %d (err=%v)", transferProbes, err)
	}

	t.Run("spamTransferFloodPrioritizesNativeAndKnownTokens", func(t *testing.T) {
		spamHash := "0x" + strings.Repeat("e", 64)
		spamLogs := make([]M, 0, 120)
		// 18 watches * 6 distinct spam tokens = 108 spam Transfer logs before the real USDC transfer.
		for i := range 108 {
			spamLogs = append(spamLogs, transferLog(addressFor(0x7000+i), router, watches[i%numWatches]))
		}
		// Real transfer of already-known USDC for watches[0] placed at the very end.
		spamLogs = append(spamLogs, transferLog(knownUSDC, router, watches[0]))

		spamTx := M{"hash": spamHash, "from": watches[0], "to": router, "value": "0x0", "blockNumber": blockHex, "blockHash": block}
		spamReceipt := M{"transactionHash": spamHash, "blockHash": block, "blockNumber": blockHex, "logs": spamLogs, "status": "0x1"}
		spamMock := mockEVMTxRPC(t, spamTx, spamReceipt, nil, block)
		defer spamMock.Close()

		ss := dbService(t, Network{RPC: spamMock.URL})
		ids := make([]int64, numWatches)
		for i, addr := range watches {
			ids[i] = registerActive(t, ss, addr)
			if _, err := ss.db.Exec("INSERT INTO assets(watch,token,name,amount) VALUES(?,'native','ETH','1000'),(?,?,'USDC','500')", ids[i], ids[i], knownUSDC); err != nil {
				t.Fatal(err)
			}
		}
		p := compact(M{"id": 2, "activity": M{"network": "base", "tx_id": spamHash, "height": 26723748, "addresses": []string{watches[0]}}})
		if _, err := ss.db.Exec("INSERT INTO inbox(source,identity,digest,network,payload,ceiling) VALUES('chainscanner','adv22-spam','d2','base',?,?)", p, ids[numWatches-1]); err != nil {
			t.Fatal(err)
		}
		step(t, ss.nextInbox)

		var jobs, probes, maxJobsPerWatch int
		if err := ss.db.QueryRow("SELECT count(*) FROM jobs").Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		if err := ss.db.QueryRow("SELECT count(*) FROM evm_probes").Scan(&probes); err != nil {
			t.Fatal(err)
		}
		if err := ss.db.QueryRow("SELECT coalesce(max(c),0) FROM (SELECT count(*) AS c FROM jobs GROUP BY watch)").Scan(&maxJobsPerWatch); err != nil {
			t.Fatal(err)
		}
		if jobs > maxEVMJobsPerTx {
			t.Fatalf("spam flood exceeded maxEVMJobsPerTx: got %d (cap %d)", jobs, maxEVMJobsPerTx)
		}
		if maxJobsPerWatch > maxEVMDirectTokensPerWatch {
			t.Fatalf("per-watch direct jobs exceeded cap: got %d (cap %d)", maxJobsPerWatch, maxEVMDirectTokensPerWatch)
		}
		if probes > maxEVMProbesPerTx {
			t.Fatalf("spam flood exceeded maxEVMProbesPerTx: got %d (cap %d)", probes, maxEVMProbesPerTx)
		}
		for _, tok := range []string{"native", knownUSDC} {
			var ok bool
			if err := ss.db.QueryRow("SELECT EXISTS(SELECT 1 FROM jobs WHERE watch=? AND token=?)", ids[0], tok).Scan(&ok); err != nil || !ok {
				t.Fatalf("high-priority token %s was crowded out by spam logs", tok)
			}
		}
	})
}

func TestEVMObservationDeduplicationAndRedelivery(t *testing.T) {
	hash := "0x" + strings.Repeat("7", 64)
	block := "0x" + strings.Repeat("8", 64)
	router := addressFor(0x8001)
	outToken := addressFor(0x8002)
	knownToken := addressFor(0x8003)
	probeContract := addressFor(0x8004)
	probeUpper := "0x" + strings.ToUpper(probeContract[2:])
	outUpper := "0x" + strings.ToUpper(outToken[2:])

	// Repeated identical Transfer logs (with mixed hex case), repeated non-Transfer
	// logs, repeated ABI address words, and matching trace frames.
	logs := make([]M, 0, 42)
	for i := range 20 {
		addr := outToken
		if i%2 == 1 {
			addr = outUpper
		}
		logs = append(logs, M{
			"address": addr,
			"topics":  []string{"0x" + transferTopic, wordAddress(router), wordAddress(walletA)},
			"data":    fmt.Sprintf("0x%064x", 10),
		})
	}
	logs = append(logs, M{
		"address": knownToken,
		"topics":  []string{"0x" + transferTopic, wordAddress(router), wordAddress(walletA)},
		"data":    fmt.Sprintf("0x%064x", 5),
	})
	customTopic := "0x" + strings.Repeat("9", 64)
	for i := range 20 {
		addr := probeContract
		if i%2 == 1 {
			addr = probeUpper
		}
		logs = append(logs, M{
			"address": addr,
			"topics":  []string{customTopic, wordAddress(walletA), wordAddress(walletA)},
			"data":    "0x" + wordAddress(walletA)[2:] + wordAddress(walletA)[2:],
		})
	}
	tx := M{"hash": hash, "from": walletB, "to": router, "value": "0x0", "blockNumber": "0xa", "blockHash": block}
	receipt := M{"transactionHash": hash, "blockHash": block, "blockNumber": "0xa", "logs": logs, "status": "0x1"}
	trace := M{"type": "CALL", "from": walletB, "to": router, "calls": []M{
		{"type": "CALL", "from": router, "to": probeContract, "input": "0x40c10f19" + wordAddress(walletA)[2:] + wordAddress(walletA)[2:]},
		{"type": "CALL", "from": router, "to": probeUpper, "input": "0x40c10f19" + wordAddress(walletA)[2:]},
	}}

	mock := mockEVMTxRPC(t, tx, receipt, trace, block)
	defer mock.Close()

	s := dbService(t, Network{RPC: mock.URL})
	widA := registerActive(t, s, walletA)
	if _, err := s.db.Exec("INSERT INTO assets(watch,token,name,amount) VALUES(?,?,'KNOWN','10')", widA, knownToken); err != nil {
		t.Fatal(err)
	}

	// Delivery 1: ChainScanner.
	p1 := compact(M{"id": 100, "activity": M{"network": "base", "tx_id": hash, "height": 10, "addresses": []string{walletA}}})
	if _, err := s.db.Exec("INSERT INTO inbox(source,identity,digest,network,payload,ceiling) VALUES('chainscanner','dup-1','dig1','base',?,?)", p1, widA); err != nil {
		t.Fatal(err)
	}
	step(t, s.nextInbox)

	var jobs1, probes1, sources1 int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs").Scan(&jobs1); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM evm_probes").Scan(&probes1); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM sources").Scan(&sources1); err != nil {
		t.Fatal(err)
	}
	// walletA should have exactly 2 jobs (outToken, knownToken) and 2 probes (probeContract, router).
	if jobs1 != 2 || probes1 != 2 || sources1 != 2 {
		t.Fatalf("unexpected deduplicated counts: jobs=%d probes=%d sources=%d", jobs1, probes1, sources1)
	}

	// Delivery 2: Broadcaster delivers the exact same observation before jobs/probes drain.
	p2 := compact(M{"schemaVersion": 1, "eventId": "ev-dup-2", "family": "evm", "network": "8453", "event": "broadcast.included", "hash": hash, "txHash": hash})
	if _, err := s.db.Exec("INSERT INTO inbox(source,identity,digest,network,payload,ceiling) VALUES('broadcaster','dup-2','dig2','base',?,?)", p2, widA); err != nil {
		t.Fatal(err)
	}
	step(t, s.nextInbox)

	var jobs2, probes2, sources2 int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs").Scan(&jobs2); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM evm_probes").Scan(&probes2); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM sources").Scan(&sources2); err != nil {
		t.Fatal(err)
	}
	if jobs2 != jobs1 || probes2 != probes1 || sources2 != 4 {
		t.Fatalf("redelivery duplicated jobs/probes: jobs=%d probes=%d sources=%d", jobs2, probes2, sources2)
	}

	// Drain jobs into snapshots, then redeliver the same observation again:
	// already-snapshotted pairs must not be re-queued into jobs.
	drain(t, s.nextJob)
	p3 := compact(M{"schemaVersion": 1, "eventId": "ev-dup-3", "family": "evm", "network": "8453", "event": "broadcast.included", "hash": hash, "txHash": hash})
	if _, err := s.db.Exec("INSERT INTO inbox(source,identity,digest,network,payload,ceiling) VALUES('broadcaster','dup-3','dig3','base',?,?)", p3, widA); err != nil {
		t.Fatal(err)
	}
	step(t, s.nextInbox)

	var jobs3, snaps3, probes3 int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs").Scan(&jobs3); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM snapshots").Scan(&snaps3); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM evm_probes").Scan(&probes3); err != nil {
		t.Fatal(err)
	}
	if jobs3 != 0 || snaps3 != 2 || probes3 != probes1 {
		t.Fatalf("post-snapshot redelivery mutated queues: jobs=%d snaps=%d probes=%d", jobs3, snaps3, probes3)
	}
}

func TestEVMNormalBatchAirdropAndMultiTokenSweepPreserved(t *testing.T) {
	block := "0x" + strings.Repeat("5", 64)
	router := addressFor(0x9000)
	transferLog := func(contract, from, to string) M {
		return M{
			"address": contract,
			"topics":  []string{"0x" + transferTopic, wordAddress(from), wordAddress(to)},
			"data":    fmt.Sprintf("0x%064x", 7),
		}
	}

	t.Run("multiTokenSweepSingleWallet", func(t *testing.T) {
		hash := "0x" + strings.Repeat("1", 64)
		logs := make([]M, 12)
		for i := range 12 {
			logs[i] = transferLog(addressFor(0x9100+i), router, walletA)
		}
		tx := M{"hash": hash, "from": walletA, "to": router, "value": "0x0", "blockNumber": "0xa", "blockHash": block}
		receipt := M{"transactionHash": hash, "blockHash": block, "blockNumber": "0xa", "logs": logs, "status": "0x1"}
		mock := mockEVMTxRPC(t, tx, receipt, nil, block)
		defer mock.Close()

		s := dbService(t, Network{RPC: mock.URL})
		wid := registerActive(t, s, walletA)
		p := compact(M{"id": 1, "activity": M{"network": "base", "tx_id": hash, "height": 10, "addresses": []string{walletA}}})
		if _, err := s.db.Exec("INSERT INTO inbox(source,identity,digest,network,payload,ceiling) VALUES('chainscanner','sweep-1','ds1','base',?,?)", p, wid); err != nil {
			t.Fatal(err)
		}
		step(t, s.nextInbox)

		var jobs int
		if err := s.db.QueryRow("SELECT count(*) FROM jobs WHERE watch=?", wid).Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		if jobs != 13 { // 12 ERC-20 tokens + native
			t.Fatalf("expected all 13 sweep jobs (12 tokens + native), got %d", jobs)
		}
	})

	t.Run("batchAirdrop32Watches", func(t *testing.T) {
		hash := "0x" + strings.Repeat("2", 64)
		token := addressFor(0x9200)
		logs := make([]M, 32)
		addrs := make([]string, 32)
		for i := range 32 {
			addrs[i] = addressFor(0x9300 + i)
			logs[i] = transferLog(token, router, addrs[i])
		}
		tx := M{"hash": hash, "from": router, "to": router, "value": "0x0", "blockNumber": "0xa", "blockHash": block}
		receipt := M{"transactionHash": hash, "blockHash": block, "blockNumber": "0xa", "logs": logs, "status": "0x1"}
		mock := mockEVMTxRPC(t, tx, receipt, nil, block)
		defer mock.Close()

		s := dbService(t, Network{RPC: mock.URL})
		ids := make([]int64, 32)
		for i, a := range addrs {
			ids[i] = registerActive(t, s, a)
		}
		p := compact(M{"id": 2, "activity": M{"network": "base", "tx_id": hash, "height": 10, "addresses": addrs}})
		if _, err := s.db.Exec("INSERT INTO inbox(source,identity,digest,network,payload,ceiling) VALUES('chainscanner','airdrop-32','da32','base',?,?)", p, ids[31]); err != nil {
			t.Fatal(err)
		}
		step(t, s.nextInbox)

		for i, wid := range ids {
			var ok bool
			if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM jobs WHERE watch=? AND token=?)", wid, token).Scan(&ok); err != nil || !ok {
				t.Fatalf("airdrop recipient %d missed direct transfer job", i)
			}
		}
		var probes int
		if err := s.db.QueryRow("SELECT count(*) FROM evm_probes").Scan(&probes); err != nil {
			t.Fatal(err)
		}
		if probes > maxEVMFallbackProbesPerTx {
			t.Fatalf("airdrop probes exceeded fallback cap: got %d (cap %d)", probes, maxEVMFallbackProbesPerTx)
		}
	})
}
