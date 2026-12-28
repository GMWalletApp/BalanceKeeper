package balancekeeper

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/tidwall/gjson"
)

func (s *Service) evmEvidence(ctx context.Context, n string, ev evidence, scanner bool) (evidence, error) {
	tx, err := s.rpc(ctx, n, "eth_getTransactionByHash", ev.hash)
	if err != nil {
		return ev, err
	}
	receipt, err := s.rpc(ctx, n, "eth_getTransactionReceipt", ev.hash)
	if err != nil {
		return ev, err
	}
	if !tx.IsObject() || !receipt.IsObject() {
		return ev, errors.New("transaction or receipt unavailable")
	}
	h, err := number(tx.Get("blockNumber"), 16)
	rh, errH := number(receipt.Get("blockNumber"), 16)
	block := strings.ToLower(tx.Get("blockHash").Str)
	if err != nil || errH != nil || rh != h || scanner && h != ev.height || !strings.EqualFold(tx.Get("hash").Str, ev.hash) || !strings.EqualFold(receipt.Get("transactionHash").Str, ev.hash) || !strings.EqualFold(receipt.Get("blockHash").Str, block) || !receipt.Get("logs").IsArray() {
		return ev, invalidEvidence
	}
	if _, err = normalizeHash("evm", block); err != nil {
		return ev, err
	}
	if _, err := canonical(n, tx.Get("from").Str); err != nil {
		return ev, invalidEvidence
	}
	if tx.Get("type").Str == "0x4" && !tx.Get("authorizationList").IsArray() {
		return ev, invalidEvidence
	}
	for _, l := range receipt.Get("logs").Array() {
		if _, err := canonical(n, l.Get("address").Str); err != nil || !l.Get("topics").IsArray() || l.Get("removed").Bool() || l.Get("blockHash").Exists() && !strings.EqualFold(l.Get("blockHash").Str, block) || l.Get("transactionHash").Exists() && !strings.EqualFold(l.Get("transactionHash").Str, ev.hash) {
			return ev, invalidEvidence
		}
		data := l.Get("data").Str
		if !strings.HasPrefix(data, "0x") {
			return ev, invalidEvidence
		}
		if _, err := hex.DecodeString(data[2:]); err != nil {
			return ev, invalidEvidence
		}
		for _, topic := range l.Get("topics").Array() {
			if _, err := normalizeHash("evm", topic.Str); err != nil {
				return ev, invalidEvidence
			}
		}
	}
	ev.data = gjson.Parse(compact(M{"transaction": json.RawMessage(tx.Raw), "receipt": json.RawMessage(receipt.Raw)}))
	ev.height, ev.block = h, block
	if receipt.Get("status").Str != "0x0" {
		tr, err := s.rpc(ctx, n, "debug_traceTransaction", ev.hash, M{"tracer": "callTracer"})
		switch {
		case err == nil && tr.IsObject() && tr.Get("type").Str != "":
			ev.trace = tr
		case err != nil && (tr.Get("error.code").Int() == -32601 || strings.Contains(strings.ToLower(tr.Get("error.message").Str), "not supported")): // The canonical receipt remains available on standard RPC nodes.
		default:
			ev.traceRetry = errors.New("transaction trace unavailable, will retry")
		}
	}
	canon, err := s.evmBlock(ctx, n, h)
	if err != nil || !strings.EqualFold(canon.Block, block) {
		return ev, invalidEvidence
	}
	return ev, nil
}

var (
	userOpTopic     = crypto.Keccak256Hash([]byte("UserOperationEvent(bytes32,address,address,uint256,bool,uint256,uint256)")).Hex()
	depositTopic    = crypto.Keccak256Hash([]byte("Deposit(address,uint256)")).Hex()
	withdrawalTopic = crypto.Keccak256Hash([]byte("Withdrawal(address,uint256)")).Hex()
)

// Per-transaction/per-observation bounds for EVM activity routing (ADV-22).
//
// A single multi-log EVM transaction can reference dozens of contracts and
// touch many watched addresses. Without bounds, job and probe generation scales
// as O(watches * contracts) (for example, a 64-log mainnet transaction across
// 18 watched addresses produced 49 jobs and 546 evm_probes, where each probe
// triggers up to 4 eth_call RPCs).
//
// Caps are sized to preserve normal DeFi swaps, ERC-4337/EIP-7702 bundles,
// multi-token transfers, and moderate batch airdrops while keeping worst-case
// RPC fanout strictly bounded:
//   - maxEVMJobsPerTx (64) and maxEVMDirectTokensPerWatch (16) cover up to a
//     64-recipient batch airdrop or a 16-token single-wallet sweep; native and
//     already-known Transfer tokens are prioritized ahead of brand-new tokens.
//   - maxEVMKnownTokenJobsPerTx (16) caps secondary knownTokens refreshes
//     allocated round-robin across strongly matched watches (native and
//     non-zero holdings first), covering typical 1-6 watch bundles while
//     preventing passive multi-watch fanout.
//   - maxEVMProbesPerTx (24) and maxEVMProbesPerWatch (4) strictly bound
//     low-confidence unknown-contract probes; maxEVMFallbackProbesPerTx (8)
//     keeps tx-wide non-direct fallback probes from crowding out directly
//     associated or newly created contracts (including on trace retries).
const (
	maxEVMJobsPerTx            = 64
	maxEVMDirectTokensPerWatch = 16
	maxEVMKnownTokenJobsPerTx  = 16
	maxEVMProbesPerTx          = 24
	maxEVMProbesPerWatch       = 4
	maxEVMFallbackProbesPerTx  = 8
	maxEVMContractsPerTx       = 32
	maxEVMDirectProbesPerAddr  = 16
)

type watchToken struct {
	id int64
	t  string
}

type watchedAddr struct {
	id   int64
	addr string
}

type evmActivity struct {
	strong            map[string]bool
	directTokens      map[string][]string
	directTokenSet    map[string]map[string]bool
	directProbes      map[string][]string
	directProbeSet    map[string]map[string]bool
	created           []string
	createdSet        map[string]bool
	touched           []string
	touchedSet        map[string]bool
	transferContracts map[string]bool
}

func newEVMActivity() *evmActivity {
	return &evmActivity{
		strong:            map[string]bool{},
		directTokens:      map[string][]string{},
		directTokenSet:    map[string]map[string]bool{},
		directProbes:      map[string][]string{},
		directProbeSet:    map[string]map[string]bool{},
		createdSet:        map[string]bool{},
		touchedSet:        map[string]bool{},
		transferContracts: map[string]bool{},
	}
}

func (a *evmActivity) markStrong(n, raw string) {
	if addr, e := canonical(n, raw); e == nil {
		a.strong[addr] = true
	}
}

func (a *evmActivity) addDirectToken(c candidates, n, rawAddr, rawToken string) {
	addr, e := canonical(n, rawAddr)
	if e != nil {
		return
	}
	tok, e := tokenID(n, rawToken)
	if e != nil {
		return
	}
	c.add(n, addr, tok)
	a.strong[addr] = true
	if a.directTokenSet[addr] == nil {
		a.directTokenSet[addr] = map[string]bool{}
	}
	if !a.directTokenSet[addr][tok] {
		a.directTokenSet[addr][tok] = true
		a.directTokens[addr] = append(a.directTokens[addr], tok)
	}
}

func (a *evmActivity) addDirectProbe(n, rawAddr, rawContract string) {
	addr, e := canonical(n, rawAddr)
	if e != nil {
		return
	}
	contract, e := canonical(n, rawContract)
	if e != nil {
		return
	}
	if a.directProbeSet[addr] == nil {
		a.directProbeSet[addr] = map[string]bool{}
	}
	if a.directProbeSet[addr][contract] || len(a.directProbes[addr]) >= maxEVMDirectProbesPerAddr {
		return
	}
	a.directProbeSet[addr][contract] = true
	a.directProbes[addr] = append(a.directProbes[addr], contract)
}

func (a *evmActivity) addCreated(n, raw string) {
	t, e := canonical(n, raw)
	if e != nil {
		return
	}
	if !a.createdSet[t] && len(a.created) < maxEVMContractsPerTx {
		a.createdSet[t] = true
		a.created = append(a.created, t)
	}
	a.addTouched(n, t)
}

func (a *evmActivity) addTouched(n, raw string) {
	t, e := canonical(n, raw)
	if e != nil {
		return
	}
	if a.touchedSet[t] || len(a.touched) >= maxEVMContractsPerTx {
		return
	}
	a.touchedSet[t] = true
	a.touched = append(a.touched, t)
}

func (a *evmActivity) markTransferContract(n, raw string) {
	if t, e := canonical(n, raw); e == nil {
		a.transferContracts[t] = true
	}
}

func parseEVM(n string, ev evidence) (candidates, *evmActivity) {
	tx, r := ev.data.Get("transaction"), ev.data.Get("receipt")
	c := candidates{}
	act := newEVMActivity()
	txFrom, txTo := tx.Get("from").Str, tx.Get("to").Str
	act.addDirectToken(c, n, txFrom, "native")
	c.touch(n, txTo)
	act.markStrong(n, txTo)
	for _, raw := range tx.Get("authorizationList").Array() {
		var auth types.SetCodeAuthorization
		if json.Unmarshal([]byte(raw.Raw), &auth) != nil || !auth.ChainID.IsZero() && (!auth.ChainID.IsUint64() || auth.ChainID.Uint64() != uint64(chainIDs[n])) {
			continue
		}
		if addr, err := auth.Authority(); err == nil {
			c.touch(n, addr.Hex())
			act.markStrong(n, addr.Hex())
		}
	}
	if r.Get("status").Str == "0x0" {
		return c, act
	}
	createdAddr := r.Get("contractAddress").Str
	if value, e := integer(tx.Get("value"), 16); e == nil && value.Sign() > 0 {
		act.addDirectToken(c, n, txTo, "native")
		act.addDirectToken(c, n, createdAddr, "native")
	}
	act.addTouched(n, txTo)
	act.addDirectProbe(n, txFrom, txTo)
	act.addCreated(n, createdAddr)
	act.addDirectProbe(n, txFrom, createdAddr)
	logs := r.Get("logs")
	for _, l := range logs.Array() {
		contract := l.Get("address").Str
		topics := l.Get("topics").Array()
		dataHex := strings.TrimPrefix(l.Get("data").Str, "0x")
		if len(topics) == 3 && strings.TrimPrefix(strings.ToLower(topics[0].Str), "0x") == transferTopic && len(dataHex) == 64 {
			act.markTransferContract(n, contract)
			for _, v := range topics[1:] {
				act.addDirectToken(c, n, topicAddr(v), contract)
			}
			continue
		}
		act.addTouched(n, contract)
		for _, a := range addressWords(c, n, dataHex) {
			act.addDirectProbe(n, a, contract)
		}
		if len(topics) == 0 {
			continue
		}
		for _, topic := range topics[1:] {
			a := topicAddr(topic)
			c.touch(n, a)
			act.addDirectProbe(n, a, contract)
		}
		switch strings.ToLower(topics[0].Str) {
		case userOpTopic:
			if len(topics) == 4 {
				act.markStrong(n, topicAddr(topics[2]))
				act.markStrong(n, topicAddr(topics[3]))
			}
		case depositTopic, withdrawalTopic:
			if len(topics) == 2 && len(l.Get("data").Str) == 66 {
				act.markStrong(n, topicAddr(topics[1]))
			}
		}
	}
	if txTo != "" {
		for _, a := range tokenParticipants(c, n, txFrom, tx.Get("input").Str) {
			act.addDirectProbe(n, a, txTo)
		}
	}
	var walk func(gjson.Result, string, string)
	walk = func(frame gjson.Result, parent, caller string) {
		if !frame.IsObject() || frame.Get("error").Str != "" || frame.Get("revertReason").Str != "" {
			return
		}
		from, to := frame.Get("from").Str, frame.Get("to").Str
		c.touch(n, from)
		c.touch(n, to)
		act.markStrong(n, from)
		act.markStrong(n, to)
		kind := strings.ToUpper(frame.Get("type").Str)
		storage, msgSender := to, from
		switch kind {
		case "DELEGATECALL":
			storage, msgSender = parent, caller
		case "CALLCODE":
			storage = parent
		case "CALL", "CREATE", "CREATE2", "SELFDESTRUCT":
			if value, e := integer(frame.Get("value"), 16); e == nil && value.Sign() > 0 {
				act.addDirectToken(c, n, from, "native")
				act.addDirectToken(c, n, to, "native")
			}
		}
		if kind == "CREATE" || kind == "CREATE2" {
			act.addCreated(n, storage)
		} else {
			act.addTouched(n, storage)
		}
		act.addDirectProbe(n, from, storage)
		act.addDirectProbe(n, to, storage)
		act.addDirectProbe(n, msgSender, storage)
		if (kind == "CALL" || kind == "DELEGATECALL" || kind == "CALLCODE") && frame.Get("output").Str != "0x"+strings.Repeat("0", 64) {
			for _, a := range tokenParticipants(c, n, msgSender, frame.Get("input").Str) {
				act.addDirectProbe(n, a, storage)
			}
		}
		for _, child := range frame.Get("calls").Array() {
			walk(child, storage, msgSender)
		}
	}
	walk(ev.trace, "", "")
	return c, act
}

type evmWorkPlan struct {
	tier1Jobs     []watchToken
	tier1Set      map[watchToken]bool
	tier2Jobs     []watchToken
	targetSet     map[watchToken]bool
	probeTier1    []watchToken
	probeTier1Set map[watchToken]bool
	probeTier2    []watchToken
}

func roundRobinPairs(watches []watchedAddr, perWatch map[int64][]string) []watchToken {
	var out []watchToken
	for i := 0; ; i++ {
		added := false
		for _, w := range watches {
			list := perWatch[w.id]
			if i < len(list) {
				out = append(out, watchToken{id: w.id, t: list[i]})
				added = true
			}
		}
		if !added {
			return out
		}
	}
}

func planEVMWork(watches []watchedAddr, knownByWatch map[int64][]string, act *evmActivity, c candidates) evmWorkPlan {
	plan := evmWorkPlan{
		tier1Set:      map[watchToken]bool{},
		targetSet:     map[watchToken]bool{},
		probeTier1Set: map[watchToken]bool{},
	}
	if act == nil {
		act = newEVMActivity()
	}
	tier1ByWatch := map[int64][]string{}
	tier2ByWatch := map[int64][]string{}
	for _, w := range watches {
		knownList := knownByWatch[w.id]
		knownSet := make(map[string]bool, len(knownList))
		for _, t := range knownList {
			knownSet[t] = true
		}
		// Prevent any direct candidate token (even if capped) from leaking into evm_probes.
		for t := range c[w.addr] {
			plan.targetSet[watchToken{w.id, t}] = true
		}
		seenDirect := map[string]bool{}
		var nativeTokens, knownDirect, newDirect []string
		addDirect := func(t string) {
			if seenDirect[t] {
				return
			}
			seenDirect[t] = true
			switch {
			case t == "native":
				nativeTokens = append(nativeTokens, t)
			case knownSet[t]:
				knownDirect = append(knownDirect, t)
			default:
				newDirect = append(newDirect, t)
			}
		}
		for _, t := range act.directTokens[w.addr] {
			addDirect(t)
		}
		// A directly associated contract that is already a registered asset
		// (for example, a silent re-mint to a previously zeroed token) is a
		// high-confidence target even for hint-only addresses.
		for _, contract := range act.directProbes[w.addr] {
			if knownSet[contract] {
				addDirect(contract)
			}
		}
		ordered := make([]string, 0, len(nativeTokens)+len(knownDirect)+len(newDirect))
		ordered = append(ordered, nativeTokens...)
		ordered = append(ordered, knownDirect...)
		ordered = append(ordered, newDirect...)
		if len(ordered) > maxEVMDirectTokensPerWatch {
			ordered = ordered[:maxEVMDirectTokensPerWatch]
		}
		tier1ByWatch[w.id] = ordered
		for _, t := range ordered {
			k := watchToken{w.id, t}
			plan.tier1Set[k] = true
			plan.targetSet[k] = true
		}
		if act.strong[w.addr] {
			for _, t := range knownList {
				k := watchToken{w.id, t}
				if plan.tier1Set[k] {
					continue
				}
				tier2ByWatch[w.id] = append(tier2ByWatch[w.id], t)
				plan.targetSet[k] = true
			}
		}
	}
	plan.tier1Jobs = roundRobinPairs(watches, tier1ByWatch)
	plan.tier2Jobs = roundRobinPairs(watches, tier2ByWatch)

	probeTier1ByWatch := map[int64][]string{}
	probeTier2ByWatch := map[int64][]string{}
	for _, w := range watches {
		seenProbe := map[string]bool{}
		addProbe1 := func(contract string) {
			k := watchToken{w.id, contract}
			if seenProbe[contract] || plan.targetSet[k] {
				return
			}
			seenProbe[contract] = true
			probeTier1ByWatch[w.id] = append(probeTier1ByWatch[w.id], contract)
			plan.probeTier1Set[k] = true
		}
		// Highest probe priority: contracts both directly associated with this
		// watch and newly created in this transaction.
		for _, contract := range act.directProbes[w.addr] {
			if act.createdSet[contract] {
				addProbe1(contract)
			}
		}
		// Next: newly created contracts for any matched watch in the bundle.
		for _, contract := range act.created {
			addProbe1(contract)
		}
		// Next: contracts directly associated with this watch in non-Transfer
		// logs, calldata, or trace frames.
		for _, contract := range act.directProbes[w.addr] {
			addProbe1(contract)
		}
		// Lower priority fallback: other tx-wide touched contracts that did not
		// solely emit standard ERC-20 Transfer logs (standard Transfer logs
		// already create direct jobs for their actual sender/recipient watches).
		for _, contract := range act.touched {
			if act.transferContracts[contract] {
				continue
			}
			k := watchToken{w.id, contract}
			if seenProbe[contract] || plan.targetSet[k] {
				continue
			}
			seenProbe[contract] = true
			probeTier2ByWatch[w.id] = append(probeTier2ByWatch[w.id], contract)
		}
	}
	plan.probeTier1 = roundRobinPairs(watches, probeTier1ByWatch)
	plan.probeTier2 = roundRobinPairs(watches, probeTier2ByWatch)
	return plan
}

// Contract-specific mints, airdrops and batches often name recipients only
// in ABI words. These are participant hints; matching a numeric argument can
// at most cause an additional confirmed balance read for a registered wallet.
func addressWords(c candidates, n, words string) []string {
	var out []string
	var seen map[string]bool
	for len(words) >= 64 {
		word := words[:64]
		words = words[64:]
		if strings.HasPrefix(word, "000000000000000000000000") && strings.Trim(word[24:], "0") != "" {
			addr, e := canonical(n, "0x"+word[24:])
			if e != nil {
				continue
			}
			c.touch(n, addr)
			if seen == nil {
				seen = map[string]bool{}
			}
			if !seen[addr] {
				seen[addr] = true
				out = append(out, addr)
			}
		}
	}
	return out
}
func tokenParticipants(c candidates, n, from, input string) []string {
	if len(input) < 10 || !strings.HasPrefix(input, "0x") {
		return nil
	}
	c.touch(n, from)
	out := addressWords(c, n, input[10:])
	if addr, e := canonical(n, from); e == nil {
		out = append(out, addr)
	}
	return out
}
