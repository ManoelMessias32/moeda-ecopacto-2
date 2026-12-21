package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// monta uma cadeia simulada válida: gênese + blocos da era antiga (10 ECO)
// e da era nova (50 ECO), minerando de verdade com dificuldade mínima.
func buildTestChain(t *testing.T, total int) []Block {
	t.Helper()
	genesisTs := int64(1700000000)
	genesis := Block{Index: 0, Timestamp: genesisTs, PrevHash: "0", Miner: "GENESIS", Difficulty: 4582120}
	genesis.Hash = genesisHash(genesis)
	// Cadeia simulada: gênese/checkpoint de teste no lugar dos reais.
	pinnedGenesisHash = genesis.Hash
	checkpointIndex = 1 << 30
	checkpointHash = ""
	blocks := []Block{genesis}
	miner := "ECO_teste123"
	for i := 1; i <= total; i++ {
		prev := blocks[i-1]
		var ts int64
		if i <= legacyLastBlock {
			ts = prev.Timestamp + 61
		} else {
			ts = prev.Timestamp + minBlockWaitSec + targetSolveSec
		}
		reward := recompensaEsperada(i, ts, genesisTs)
		diff := prev.Difficulty
		if i > legacyLastBlock {
			diff = dificuldadeEsperada(prev, ts, prev.Timestamp)
		}
		// minera: procura nonce abaixo do alvo
		target := targetFor(prev.Difficulty, i)
		var nonce uint64
		var hash string
		for {
			h, prefix := workHash(i, prev.Hash, miner, ts, nonce)
			if prefix <= target {
				hash = h
				break
			}
			nonce++
		}
		blocks = append(blocks, Block{
			Index: i, Timestamp: ts, WorkTimestamp: ts, PrevHash: prev.Hash,
			Hash: hash, Nonce: nonce, Miner: miner, Difficulty: diff,
			Reward: EcoAmount(reward), Transactions: []Transaction{},
		})
	}
	return blocks
}

func TestValidateChainAceitaERecusaAdulterado(t *testing.T) {
	blocks := buildTestChain(t, 8)
	now := blocks[len(blocks)-1].Timestamp + 3600
	supply, err := validateChain(blocks, now, nil, false)
	if err != nil {
		t.Fatalf("cadeia válida recusada: %v", err)
	}
	want := uint64(4)*legacyReward + uint64(4)*initialReward
	if supply != want {
		t.Fatalf("oferta = %d, esperado %d", supply, want)
	}

	cases := []struct {
		name   string
		mutate func([]Block)
	}{
		{"hash anterior trocado", func(b []Block) { b[6].PrevHash = strings.Repeat("a", 64) }},
		{"recompensa maior", func(b []Block) { b[6].Reward = EcoAmount(initialReward * 2) }},
		{"nonce adulterado (PoW)", func(b []Block) { b[6].Nonce++ }},
		{"dificuldade fora do ajuste", func(b []Block) { b[6].Difficulty = minDifficulty }},
		{"bloco cedo demais", func(b []Block) { b[6].Timestamp = b[5].Timestamp + 10 }},
		{"minerador trocado", func(b []Block) { b[6].Miner = "ECO_outro" }},
	}
	for _, tc := range cases {
		cp := append([]Block(nil), blocks...)
		tc.mutate(cp)
		if _, err := validateChain(cp, now, nil, false); err == nil {
			t.Fatalf("%s: bloco adulterado foi aceito", tc.name)
		} else {
			t.Logf("%s recusado: %v", tc.name, err)
		}
	}
}

func TestNodeVazioSincronizaEValida(t *testing.T) {
	blocks := buildTestChain(t, 8)
	seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/node/blocks" {
			http.NotFound(w, r)
			return
		}
		var from int
		fmt.Sscanf(r.URL.Query().Get("from"), "%d", &from)
		out := []Block{}
		if from < len(blocks) {
			out = blocks[from:]
		}
		writeJSON(w, blocksResponse{Blocks: out, Height: len(blocks), Tip: blocks[len(blocks)-1].Hash})
	}))
	defer seed.Close()

	n := &node{cfg: config{Seed: seed.URL}, dir: t.TempDir(),
		client: &http.Client{Timeout: 5 * time.Second}, peers: map[string]peerInfo{}, nodeID: "NODE_teste"}
	added, err := n.syncFrom(seed.URL)
	if err != nil {
		t.Fatalf("sincronização falhou: %v", err)
	}
	if added != len(blocks) || n.height() != len(blocks) {
		t.Fatalf("added=%d height=%d", added, n.height())
	}
	// segunda sincronização não duplica
	added, err = n.syncFrom(seed.URL)
	if err != nil || added != 0 {
		t.Fatalf("ressincronizar: added=%d err=%v", added, err)
	}
	// cópia local gravada e recarregável
	n2 := &node{cfg: config{Seed: seed.URL}, dir: n.dir,
		client: n.client, peers: map[string]peerInfo{}}
	if err := n2.load(); err != nil {
		t.Fatalf("recarregar cópia local: %v", err)
	}
	if n2.height() != len(blocks) || n2.supply != n.supply {
		t.Fatalf("cópia local diverge: height=%d supply=%d", n2.height(), n2.supply)
	}
}

func TestDoisNodesTrocamBloco(t *testing.T) {
	blocks := buildTestChain(t, 8)
	mkNode := func(with []Block) *node {
		n := &node{dir: t.TempDir(), client: &http.Client{Timeout: 5 * time.Second},
			peers: map[string]peerInfo{}, nodeID: newNodeID()}
		if _, err := n.appendBlocks(with, false); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a := mkNode(blocks)     // node completo
	b := mkNode(blocks[:5]) // node atrasado
	srvA := httptest.NewServer(a.handler())
	defer srvA.Close()
	srvB := httptest.NewServer(b.handler())
	defer srvB.Close()
	a.cfg.Seed = srvB.URL // announce de volta não quebra
	b.cfg.Seed = srvA.URL

	// B busca os blocos que faltam direto do par A
	added, err := b.syncFrom(srvA.URL)
	if err != nil || added != 4 || b.height() != len(blocks) {
		t.Fatalf("sync entre pares: added=%d height=%d err=%v", added, b.height(), err)
	}

	// Bloco novo válido chega em B via POST /node/block e é aceito;
	// o mesmo bloco adulterado é recusado.
	extra := buildTestChain(t, 9)[9]
	payload, _ := json.Marshal(map[string]interface{}{"block": extra})
	resp, err := http.Post(srvB.URL+"/node/block", "application/json", bytes.NewReader(payload))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST bloco válido: %v %v", resp, err)
	}
	resp.Body.Close()
	if b.height() != 10 {
		t.Fatalf("altura após bloco do par: %d", b.height())
	}
	bad := extra
	bad.Index = 10
	bad.PrevHash = extra.Hash
	bad.Reward = EcoAmount(initialReward * 10)
	payload, _ = json.Marshal(map[string]interface{}{"block": bad})
	resp, err = http.Post(srvB.URL+"/node/block", "application/json", bytes.NewReader(payload))
	if err != nil || resp.StatusCode == http.StatusOK {
		t.Fatalf("bloco adulterado aceito pelo par: %v %v", resp, err)
	}
	resp.Body.Close()
}

func TestMineradorViaNodeLocal(t *testing.T) {
	blocks := buildTestChain(t, 6)
	// semente falsa: trabalho, envio e blocos
	seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mine/work":
			writeJSON(w, map[string]interface{}{"next_index": 7, "prev_hash": blocks[6].Hash})
		case "/mine/submit":
			writeJSON(w, map[string]interface{}{"status": "Bloco validado e recompensado"})
		case "/node/blocks":
			var from int
			fmt.Sscanf(r.URL.Query().Get("from"), "%d", &from)
			out := []Block{}
			if from < len(blocks) {
				out = blocks[from:]
			}
			writeJSON(w, blocksResponse{Blocks: out, Height: len(blocks), Tip: blocks[6].Hash})
		case "/node/announce":
			writeJSON(w, map[string]interface{}{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer seed.Close()

	n := &node{cfg: config{Seed: seed.URL}, dir: t.TempDir(),
		client: &http.Client{Timeout: 5 * time.Second}, peers: map[string]peerInfo{}, nodeID: "NODE_teste"}
	if _, err := n.syncFrom(seed.URL); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(n.handler())
	defer srv.Close()

	// minerador pede trabalho ao node local
	resp, err := http.Get(srv.URL + "/mine/work?address=ECO_teste123")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("work via node: %v %v", resp, err)
	}
	resp.Body.Close()
	// e envia o bloco pelo node local
	resp, err = http.Post(srv.URL+"/mine/submit", "application/json",
		strings.NewReader(`{"address":"ECO_teste123","index":7}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("submit via node: %v %v", resp, err)
	}
	resp.Body.Close()
	// status do node
	resp, err = http.Get(srv.URL + "/node/status")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %v %v", resp, err)
	}
	var st map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if int(st["height"].(float64)) != len(blocks) {
		t.Fatalf("status height: %v", st)
	}
}

// Bloco de transferência falso de par (sem assinatura) é recusado
// depois do checkpoint; o mesmo bloco assinado pelo servidor entra.
// Gênese de outra rede e URL privada de par também são recusados.
func TestTransferenciaFalsaGenesisErradoEURLPrivada(t *testing.T) {
	blocks := buildTestChain(t, 8)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	checkpointIndex = 8 // histórico antigo até aqui; novo precisa assinar
	defer func() { checkpointIndex = 1 << 30 }()

	mkTxBlock := func(sign bool) Block {
		prev := blocks[len(blocks)-1]
		b := Block{
			Index: prev.Index + 1, Timestamp: prev.Timestamp + 60,
			PrevHash: prev.Hash, Miner: "NETWORK_TX", Difficulty: prev.Difficulty,
			Transactions: []Transaction{{
				ID: "TX_teste", From: "ECO_teste123", To: "ECO_outro",
				Amount: EcoAmount(10 * ecoScale), Fee: EcoAmount(10 * ecoScale * 2 / 100),
				Timestamp: prev.Timestamp + 60,
			}},
		}
		b.Hash = genesisHash(b)
		if sign {
			b.Signature = hex.EncodeToString(ed25519.Sign(priv, txBlockSigningPayload(b)))
		}
		return b
	}
	n := &node{dir: t.TempDir(), client: &http.Client{Timeout: 5 * time.Second},
		peers: map[string]peerInfo{}, txPubKey: pub}
	if _, err := n.appendBlocks(blocks, false); err != nil {
		t.Fatal(err)
	}
	if _, err := n.appendBlocks([]Block{mkTxBlock(false)}, false); err == nil {
		t.Fatal("transferência falsa sem assinatura de par foi aceita")
	}
	if n.height() != len(blocks) {
		t.Fatal("bloco falso entrou na cópia local")
	}
	if _, err := n.appendBlocks([]Block{mkTxBlock(true)}, false); err != nil {
		t.Fatalf("transferência assinada recusada: %v", err)
	}
	// Assinatura adulterada também recusa.
	bad := mkTxBlock(true)
	bad.Index++
	bad.PrevHash = n.blocks[len(n.blocks)-1].Hash
	bad.Hash = genesisHash(bad)
	if _, err := n.appendBlocks([]Block{bad}, false); err == nil {
		t.Fatal("transferência com assinatura de outro bloco foi aceita")
	}
	// Gênese de outra rede.
	pinnedGenesisHash = realGenesisHash
	defer func() { pinnedGenesisHash = blocks[0].Hash }()
	if _, err := validateChain(blocks, blocks[len(blocks)-1].Timestamp+3600, pub, false); err == nil {
		t.Fatal("cadeia com gênese de outra rede foi aceita")
	}
	// URL privada/local de par descoberto.
	for _, u := range []string{
		"http://127.0.0.1:8090", "http://192.168.0.10:8090",
		"http://10.0.0.5", "http://localhost:8090",
		"https://node.local", "http://[::1]:8090",
		"http://100.64.0.1:8090", "ftp://exemplo.com",
	} {
		if safeDiscoveredPeerURL(u) {
			t.Fatalf("URL privada/inválida aceita: %s", u)
		}
	}
	if !safeDiscoveredPeerURL("https://8.8.8.8:8090") {
		t.Fatal("URL pública recusada")
	}
}
