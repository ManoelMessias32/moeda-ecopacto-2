package main

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupIsolatedState(t *testing.T) func() {
	t.Helper()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmpDir := t.TempDir()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	dbPathOverride = ""
	lastBackupAt = time.Time{}
	origAdminKey := ADMIN_KEY_VAL
	ADMIN_KEY_VAL = "chave-de-teste-assinatura"
	stateMu.Lock()
	activeMiners = make(map[string]MinerActivity)
	initSystem()
	stateMu.Unlock()

	return func() {
		ADMIN_KEY_VAL = origAdminKey
		_ = os.Chdir(origWd)
		_ = os.Remove(filepath.Join(tmpDir, DB_FILE))
	}
}

func solvePoWForTest(index int, prevHash, miner string, ts int64, difficulty uint64) (uint64, string) {
	target := targetForDifficulty(difficulty)
	var nonce uint64
	for {
		nonce++
		hash, prefix := calculateWorkHash(index, prevHash, miner, ts, nonce)
		if prefix <= target {
			return nonce, hash
		}
	}
}

func TestBlockCycleSupplyAndDynamicDifficulty(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()

	// 1. Estado inicial (Gênesis)
	stateMu.Lock()
	syncTokenomicsTotalsLocked()
	if state.Tokenomics.MaxSupply != EcoAmount(30000000000*ECO_SCALE) {
		t.Fatalf("MaxSupply esperado 30B ECO, obtido %s", state.Tokenomics.MaxSupply)
	}
	if state.Tokenomics.TotalSupply != 0 {
		t.Fatalf("TotalSupply inicial esperado 0 (sem reserva), obtido %s", state.Tokenomics.TotalSupply)
	}
	if state.Wallets[ADMIN_WALLET_ADDR].Balance != 0 {
		t.Fatalf("carteira admin deveria nascer zerada, sem reserva: %s", state.Wallets[ADMIN_WALLET_ADDR].Balance)
	}
	if state.Tokenomics.CirculatingSupply != 0 {
		t.Fatalf("CirculatingSupply inicial esperado 0, obtido %d", state.Tokenomics.CirculatingSupply)
	}

	// Cria carteira de minerador comum
	minerAddr := "ECO_testminer00000000000001"
	state.Wallets[minerAddr] = &Wallet{
		Address:      minerAddr,
		Balance:      0,
		Email:        "miner@ecopacto.org",
		Name:         "Minerador Teste",
		SessionToken: "tok_miner",
	}

	// 2. Minera Bloco #1 (validação + recompensa imediata + atualização de supply)
	t0 := time.Now().Unix()
	prevHash := state.Blockchain[len(state.Blockchain)-1].Hash
	diff0 := getNetworkDifficultyLocked()
	nonce1, hash1 := solvePoWForTest(1, prevHash, minerAddr, t0, diff0)
	res1, code1, err1 := processMinedBlockLocked(minerAddr, 1, prevHash, t0, nonce1, hash1, 2500, t0)
	stateMu.Unlock()

	if code1 != http.StatusOK || err1 != "" {
		t.Fatalf("Falha ao minerar bloco #1: code=%d err=%s", code1, err1)
	}
	if res1["reward"].(EcoAmount) != EcoAmount(50*ECO_SCALE) {
		t.Fatalf("Recompensa esperada 50 ECO, obtida %v", res1["reward"])
	}
	if state.Wallets[minerAddr].Balance != EcoAmount(50*ECO_SCALE) {
		t.Fatalf("Saldo do minerador esperado 50.00000, obtido %s", state.Wallets[minerAddr].Balance)
	}
	if state.Tokenomics.CirculatingSupply != EcoAmount(50*ECO_SCALE) {
		t.Fatalf("Supply Circulante esperado 50 ECO, obtido %s", state.Tokenomics.CirculatingSupply)
	}

	// 3. Tentar minerar Bloco #2 antes da espera mínima de 9 minutos -> DEVE ser bloqueado (429)
	stateMu.Lock()
	prevHash2 := state.Blockchain[len(state.Blockchain)-1].Hash
	diff1 := getNetworkDifficultyLocked()
	nonceEarly, hashEarly := solvePoWForTest(2, prevHash2, minerAddr, t0+10, diff1)
	_, codeEarly, _ := processMinedBlockLocked(minerAddr, 2, prevHash2, t0+10, nonceEarly, hashEarly, 2500, t0+10)
	stateMu.Unlock()
	if codeEarly != http.StatusTooManyRequests {
		t.Fatalf("Esperado HTTP 429 durante a espera entre blocos, obtido %d", codeEarly)
	}

	// 4. Após a espera, mineradores rápidos demais (resolve em 3s) -> Dificuldade SOBE
	stateMu.Lock()
	tFast := t0 + MIN_BLOCK_WAIT_SEC + 3
	nonceFast, hashFast := solvePoWForTest(2, prevHash2, minerAddr, tFast, diff1)
	res2, code2, err2 := processMinedBlockLocked(minerAddr, 2, prevHash2, tFast, nonceFast, hashFast, 9000, tFast)
	stateMu.Unlock()
	if code2 != http.StatusOK || err2 != "" {
		t.Fatalf("Falha ao minerar bloco #2: code=%d err=%s", code2, err2)
	}
	if res2["difficulty"].(uint64) <= diff1 || res2["difficulty_trend"] != "UP" {
		t.Fatalf("Esperado dificuldade SUBIR para mineradores rápidos: antiga=%d nova=%v trend=%v", diff1, res2["difficulty"], res2["difficulty_trend"])
	}
	if state.Tokenomics.CirculatingSupply != EcoAmount(100*ECO_SCALE) {
		t.Fatalf("Supply após bloco #2 inconsistente: circ=%s", state.Tokenomics.CirculatingSupply)
	}

	// 5. Após a espera, mineradores lentos demais (resolve em 300s) -> Dificuldade DESCE
	stateMu.Lock()
	prevHash3 := state.Blockchain[len(state.Blockchain)-1].Hash
	diff2 := getNetworkDifficultyLocked()
	tSlow := tFast + MIN_BLOCK_WAIT_SEC + 300
	nonceSlow, hashSlow := solvePoWForTest(3, prevHash3, minerAddr, tSlow, diff2)
	res3, code3, err3 := processMinedBlockLocked(minerAddr, 3, prevHash3, tSlow, nonceSlow, hashSlow, 300, tSlow)
	stateMu.Unlock()
	if code3 != http.StatusOK || err3 != "" {
		t.Fatalf("Falha ao minerar bloco #3: code=%d err=%s", code3, err3)
	}
	if res3["difficulty"].(uint64) >= diff2 || res3["difficulty_trend"] != "DOWN" {
		t.Fatalf("Esperado dificuldade DESCER para mineradores lentos: antiga=%d nova=%v trend=%v", diff2, res3["difficulty"], res3["difficulty_trend"])
	}
}

func TestSecurityAndEndpoints(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()

	router := setupRouter()

	// 1. Ataque de personificação da carteira administrativa sem token Google -> 401
	reqAdminSpoof := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(`{"email":"`+"dono@exemplo.com"+`","name":"Hacker"}`))
	recAdminSpoof := httptest.NewRecorder()
	router.ServeHTTP(recAdminSpoof, reqAdminSpoof)
	if recAdminSpoof.Code != http.StatusUnauthorized {
		t.Fatalf("Esperado 401 ao tentar logar admin sem Google JWT, obtido %d", recAdminSpoof.Code)
	}

	// 2. GET em /mine/submit (tentativa antiga de cunhagem sem PoW) -> 405
	reqGetMine := httptest.NewRequest(http.MethodGet, "/mine/submit?address="+ADMIN_WALLET_ADDR, nil)
	recGetMine := httptest.NewRecorder()
	router.ServeHTTP(recGetMine, reqGetMine)
	if recGetMine.Code != http.StatusMethodNotAllowed {
		t.Fatalf("Esperado 405 em GET /mine/submit, obtido %d", recGetMine.Code)
	}

	// 3. POST /mine/submit com PoW falso -> 400
	stateMu.Lock()
	prevHash := state.Blockchain[0].Hash
	stateMu.Unlock()
	fakeBody, _ := json.Marshal(map[string]interface{}{
		"address":   ADMIN_WALLET_ADDR,
		"index":     1,
		"prev_hash": prevHash,
		"timestamp": time.Now().Unix(),
		"nonce":     12345,
		"hash":      "0000deadbeef",
	})
	reqFakePoW := httptest.NewRequest(http.MethodPost, "/mine/submit", bytes.NewReader(fakeBody))
	recFakePoW := httptest.NewRecorder()
	router.ServeHTTP(recFakePoW, reqFakePoW)
	if recFakePoW.Code != http.StatusBadRequest {
		t.Fatalf("Esperado 400 para PoW falso, obtido %d", recFakePoW.Code)
	}

	// 4. /send sem session_token -> 401
	stateMu.Lock()
	destAddr := "ECO_dest00000000000000000001"
	state.Wallets[destAddr] = &Wallet{Address: destAddr, Balance: 0, Email: "dest@eco.org", Name: "Dest"}
	state.Wallets[ADMIN_WALLET_ADDR].SessionToken = "valid_admin_token"
	state.Wallets[ADMIN_WALLET_ADDR].Balance = EcoAmount(10000 * ECO_SCALE) // saldo minerado simulado (sem reserva)
	stateMu.Unlock()

	reqUnauthSend := httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(`{"from":"`+ADMIN_WALLET_ADDR+`","to":"`+destAddr+`","amount":100}`))
	recUnauthSend := httptest.NewRecorder()
	router.ServeHTTP(recUnauthSend, reqUnauthSend)
	if recUnauthSend.Code != http.StatusUnauthorized {
		t.Fatalf("Esperado 401 em /send sem token de sessão, obtido %d", recUnauthSend.Code)
	}

	// 5. /send autorizado -> queima 2% e registra transação no explorador
	reqAuthSend := httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(`{"from":"`+ADMIN_WALLET_ADDR+`","to":"`+destAddr+`","amount":1000,"session_token":"valid_admin_token"}`))
	recAuthSend := httptest.NewRecorder()
	router.ServeHTTP(recAuthSend, reqAuthSend)
	if recAuthSend.Code != http.StatusOK {
		t.Fatalf("Esperado 200 em /send autorizado, obtido %d (%s)", recAuthSend.Code, recAuthSend.Body.String())
	}
	if state.Tokenomics.Burned != EcoAmount(20*ECO_SCALE) {
		t.Fatalf("Queima esperada de 20 ECO (2%%), obtido %s", state.Tokenomics.Burned)
	}

	// 6. Privacidade: /wallet e /explorer/search NÃO podem vazar e-mail nem session_token
	reqPubWallet := httptest.NewRequest(http.MethodGet, "/wallet?address="+ADMIN_WALLET_ADDR, nil)
	recPubWallet := httptest.NewRecorder()
	router.ServeHTTP(recPubWallet, reqPubWallet)
	bodyStr := recPubWallet.Body.String()
	if strings.Contains(bodyStr, "dono@exemplo.com") || strings.Contains(bodyStr, "valid_admin_token") {
		t.Fatalf("VAZAMENTO DE PRIVACIDADE em /wallet: %s", bodyStr)
	}
}

// ---- PREÇO CONSENSUAL P2P ----

func p2pSetupWallets() (seller, buyer string) {
	seller = "ECO_p2pseller00000000000001"
	buyer = "ECO_p2pbuyer000000000000001"
	stateMu.Lock()
	state.Wallets[seller] = &Wallet{Address: seller, Balance: EcoAmount(100000 * ECO_SCALE), Name: "Vendedor", SessionToken: "tok_seller", TokenExpiry: time.Now().Unix() + 3600}
	state.Wallets[buyer] = &Wallet{Address: buyer, Balance: 0, Name: "Comprador"}
	stateMu.Unlock()
	return seller, buyer
}

func p2pSend(t *testing.T, router http.Handler, from, to string, amount uint64, isP2P bool, usd float64) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]interface{}{
		"from": from, "to": to, "amount": EcoAmount(amount * ECO_SCALE),
		"session_token": "tok_seller", "is_p2p": isP2P, "p2p_usd": usd,
	})
	req := httptest.NewRequest(http.MethodPost, "/send", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestP2PFirstTradesFreeAndPriceForms(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	seller, buyer := p2pSetupWallets()
	router := setupRouter()

	// Sem negociações: preço 0, nada inventado.
	stateMu.Lock()
	stats := p2pMarketStatsLocked(time.Now().Unix())
	stateMu.Unlock()
	if stats["price_usd"].(float64) != 0 || stats["p2p_trades_count"].(int) != 0 {
		t.Fatalf("sem negociações o preço deve ser 0: %v", stats)
	}

	// Primeiras negociações livres, nos valores que as pessoas combinarem:
	// 10 ECO por 1 USD, 3 ECO por 1 USD, 10 ECO por 2 USD.
	for _, tr := range []struct {
		amount uint64
		usd    float64
	}{{10, 1}, {3, 1}, {10, 2}} {
		if rec := p2pSend(t, router, seller, buyer, tr.amount, true, tr.usd); rec.Code != http.StatusOK {
			t.Fatalf("negociação P2P %d ECO por $%v deveria passar: %d %s", tr.amount, tr.usd, rec.Code, rec.Body.String())
		}
	}

	stateMu.Lock()
	stats = p2pMarketStatsLocked(time.Now().Unix())
	tradeCount := len(state.P2PTrades)
	stateMu.Unlock()
	if tradeCount != 3 {
		t.Fatalf("esperadas 3 negociações registradas, obtidas %d", tradeCount)
	}
	// Mediana de 0.10, 0.333... e 0.20 = 0.20
	if price := stats["price_usd"].(float64); price < 0.199 || price > 0.201 {
		t.Fatalf("preço mediano esperado ~0.20, obtido %v", price)
	}
	if !stats["p2p_reference_formed"].(bool) {
		t.Fatalf("referência deveria estar formada após 3 negociações")
	}
	if vol := stats["volume_24h_usd"].(float64); vol != 4 {
		t.Fatalf("volume 24h esperado 4 USD, obtido %v", vol)
	}
	if recent := stats["recent_p2p_trades"].([]map[string]interface{}); len(recent) != 3 {
		t.Fatalf("esperadas 3 negociações recentes, obtidas %d", len(recent))
	}
	if cap := stats["market_cap_usd"].(float64); cap <= 0 {
		t.Fatalf("market cap deveria ser preço x circulante, obtido %v", cap)
	}
}

func TestP2PTrapsEnforcedOnServer(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	seller, buyer := p2pSetupWallets()
	router := setupRouter()

	// Referência formada em 0.10 USD/ECO (3 negociações).
	stateMu.Lock()
	for i := 0; i < 3; i++ {
		recordP2PTradeLocked("TX_seed", EcoAmount(10*ECO_SCALE), 1, 0.10, time.Now().Unix())
	}
	balanceBefore := state.Wallets[seller].Balance
	stateMu.Unlock()

	// Pump: 10 ECO por 10 USD = 1.00/ECO > 3x 0.10 -> rejeita no servidor.
	if rec := p2pSend(t, router, seller, buyer, 10, true, 10); rec.Code != http.StatusBadRequest {
		t.Fatalf("pump deveria ser rejeitado (400), obtido %d %s", rec.Code, rec.Body.String())
	}
	// Dump: 100 ECO por 1 USD = 0.01/ECO < 0.10/3 -> rejeita no servidor.
	if rec := p2pSend(t, router, seller, buyer, 100, true, 1); rec.Code != http.StatusBadRequest {
		t.Fatalf("dump deveria ser rejeitado (400), obtido %d %s", rec.Code, rec.Body.String())
	}
	// Rejeição não mexe em saldo nem registra negociação.
	stateMu.Lock()
	if state.Wallets[seller].Balance != balanceBefore || len(state.P2PTrades) != 3 {
		t.Fatalf("negociação rejeitada alterou estado: saldo=%s trades=%d", state.Wallets[seller].Balance, len(state.P2PTrades))
	}
	stateMu.Unlock()

	// Dentro da faixa (10 ECO por 2 USD = 0.20/ECO): aceita.
	if rec := p2pSend(t, router, seller, buyer, 10, true, 2); rec.Code != http.StatusOK {
		t.Fatalf("negociação dentro da faixa deveria passar: %d %s", rec.Code, rec.Body.String())
	}
}

func TestP2PValidationAndSimpleTransferUnaffected(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	seller, buyer := p2pSetupWallets()
	router := setupRouter()

	if rec := p2pSend(t, router, seller, buyer, 10, true, 0); rec.Code != http.StatusBadRequest {
		t.Fatalf("P2P com USD zero deveria ser rejeitado, obtido %d", rec.Code)
	}
	if rec := p2pSend(t, router, seller, buyer, 10, true, -5); rec.Code != http.StatusBadRequest {
		t.Fatalf("P2P com USD negativo deveria ser rejeitado, obtido %d", rec.Code)
	}
	// Transferência simples ignora p2p_usd e não forma preço.
	if rec := p2pSend(t, router, seller, buyer, 10, false, 999); rec.Code != http.StatusOK {
		t.Fatalf("transferência simples deveria passar: %d %s", rec.Code, rec.Body.String())
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	if len(state.P2PTrades) != 0 {
		t.Fatalf("transferência simples não pode registrar negociação P2P")
	}
}

func TestP2POldDatabaseCompatibility(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()

	// blockchain.db antigo, sem o campo p2p_trades.
	oldJSON := []byte(`{"blockchain":[],"wallets":{},"emails":{},"difficulty":4582120}`)
	var loaded AppState
	if err := json.Unmarshal(oldJSON, &loaded); err != nil {
		t.Fatalf("banco antigo deveria carregar: %v", err)
	}
	if len(loaded.P2PTrades) != 0 {
		t.Fatalf("banco antigo deveria resultar em zero negociações")
	}
	stateMu.Lock()
	state.P2PTrades = loaded.P2PTrades
	stats := p2pMarketStatsLocked(time.Now().Unix())
	// E o formato novo persiste e recarrega as negociações.
	recordP2PTradeLocked("TX_abc", EcoAmount(10*ECO_SCALE), 1, 0.10, time.Now().Unix())
	data, err := json.Marshal(state)
	stateMu.Unlock()
	if stats["price_usd"].(float64) != 0 {
		t.Fatalf("preço sem negociações deve ser 0")
	}
	if err != nil {
		t.Fatal(err)
	}
	var reloaded AppState
	if err := json.Unmarshal(data, &reloaded); err != nil {
		t.Fatal(err)
	}
	if len(reloaded.P2PTrades) != 1 || reloaded.P2PTrades[0].PricePerECO != 0.10 {
		t.Fatalf("negociação P2P não persistiu: %+v", reloaded.P2PTrades)
	}
}

func TestP2PMedianIgnoresOutlier(t *testing.T) {
	trades := []P2PTrade{
		{PricePerECO: 0.10}, {PricePerECO: 0.11}, {PricePerECO: 0.10},
		{PricePerECO: 0.12}, {PricePerECO: 50.0},
	}
	price, ok := p2pMedianPriceLocked(trades)
	if !ok || price != 0.11 {
		t.Fatalf("mediana esperada 0.11 (outlier ignorado), obtido %v", price)
	}
}

// ---- VALORES QUEBRADOS (5 casas) + PERSISTÊNCIA ----

func TestEcoAmountParseFormat(t *testing.T) {
	cases := map[string]EcoAmount{
		"10":      EcoAmount(10 * ECO_SCALE),
		"1.89000": 189000,
		"1,89":    189000,
		"0.00001": 1,
		"2.50000": 250000,
	}
	for text, want := range cases {
		got, err := ParseEcoAmount(text)
		if err != nil || got != want {
			t.Fatalf("ParseEcoAmount(%q) = %v, %v; esperado %d unidades", text, got, err, want)
		}
	}
	for _, bad := range []string{"1.890001", "-1", "abc", "1.2.3", "", "999999999999999"} {
		if _, err := ParseEcoAmount(bad); err == nil {
			t.Fatalf("ParseEcoAmount(%q) deveria rejeitar", bad)
		}
	}
	if EcoAmount(189000).String() != "1.89" || EcoAmount(10*ECO_SCALE).String() != "10" {
		t.Fatalf("formatação inesperada: %s / %s", EcoAmount(189000), EcoAmount(10*ECO_SCALE))
	}
	// JSON: número e string, sempre exato.
	var a EcoAmount
	if err := json.Unmarshal([]byte(`1.89000`), &a); err != nil || a != 189000 {
		t.Fatalf("unmarshal número: %v %v", a, err)
	}
	if err := json.Unmarshal([]byte(`"0.00001"`), &a); err != nil || a != 1 {
		t.Fatalf("unmarshal string: %v %v", a, err)
	}
	if err := json.Unmarshal([]byte(`1.890001`), &a); err == nil {
		t.Fatalf("6 casas decimais deveriam ser rejeitadas")
	}
}

func TestMigrationOldIntegerDatabase(t *testing.T) {
	tmpDir := t.TempDir()
	dbPathOverride = filepath.Join(tmpDir, "data", "blockchain.db")
	defer func() { dbPathOverride = "" }()
	lastBackupAt = time.Time{}
	if err := os.MkdirAll(filepath.Dir(dbPathOverride), 0700); err != nil {
		t.Fatal(err)
	}
	// Banco antigo: saldos inteiros, sem schema_version.
	old := `{"blockchain":[{"index":0,"timestamp":1700000000,"transactions":[],"prev_hash":"0","hash":"abc","nonce":0,"miner":"GENESIS","difficulty":4582120,"reward":0}],` +
		`"wallets":{"ECO_old":{"address":"ECO_old","balance":10,"pending":0,"name":"Antigo"},"` + ADMIN_WALLET_ADDR + `":{"address":"` + ADMIN_WALLET_ADDR + `","balance":10000000000,"pending":0,"name":"Admin"}},` +
		`"emails":{},"tokenomics":{"max_supply":350000000000,"burned":3},"difficulty":4582120}`
	if err := os.WriteFile(dbPathOverride, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	stateMu.Lock()
	loadState()
	balance := state.Wallets["ECO_old"].Balance
	burned := state.Tokenomics.Burned
	schema := state.SchemaVersion
	stateMu.Unlock()
	if balance != EcoAmount(10*ECO_SCALE) {
		t.Fatalf("migração: 10 deveria virar 10.00000 ECO (%d unidades), obtido %s", 10*ECO_SCALE, balance)
	}
	if burned != EcoAmount(3*ECO_SCALE) || schema != SCHEMA_VERSION {
		t.Fatalf("migração inconsistente: burned=%s schema=%d", burned, schema)
	}
	// Recarregar o arquivo migrado NÃO pode multiplicar de novo.
	stateMu.Lock()
	loadState()
	balance2 := state.Wallets["ECO_old"].Balance
	stateMu.Unlock()
	if balance2 != balance {
		t.Fatalf("segunda carga alterou saldo: %s -> %s", balance, balance2)
	}
	// Backup pré-migração existe em backups/.
	entries, err := os.ReadDir(filepath.Join(tmpDir, "data", "backups"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("backup automático não foi criado: %v", err)
	}
}

func TestDecimalTransferFeeExact(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	seller, buyer := p2pSetupWallets()
	router := setupRouter()
	stateMu.Lock()
	sellerBefore := state.Wallets[seller].Balance
	stateMu.Unlock()

	// 1.89000 ECO: taxa 2% = 0.03780 exata, sem criar nem sumir unidade.
	body := `{"from":"` + seller + `","to":"` + buyer + `","amount":"1.89000","session_token":"tok_seller"}`
	req := httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(body))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("transferência decimal falhou: %d %s", rec.Code, rec.Body.String())
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	if got := state.Wallets[buyer].Balance; got != 189000 {
		t.Fatalf("comprador deveria ter 1.89000, tem %s", got)
	}
	if got := sellerBefore - state.Wallets[seller].Balance; got != 189000+3780 {
		t.Fatalf("débito deveria ser 1.89000+0.03780, foi %s", got)
	}
	if state.Tokenomics.Burned != 3780 {
		t.Fatalf("queima deveria ser 0.03780, foi %s", state.Tokenomics.Burned)
	}
	// Mais de 5 casas e zero: rejeita sem mexer em saldo.
	for _, amount := range []string{`"1.890001"`, `0`, `-5`} {
		b := `{"from":"` + seller + `","to":"` + buyer + `","amount":` + amount + `,"session_token":"tok_seller"}`
		r := httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(b))
		rc := httptest.NewRecorder()
		router.ServeHTTP(rc, r)
		if rc.Code == http.StatusOK {
			t.Fatalf("amount %s deveria ser rejeitado", amount)
		}
	}
	if state.Wallets[buyer].Balance != 189000 {
		t.Fatalf("rejeições alteraram saldo: %s", state.Wallets[buyer].Balance)
	}
}

func TestDecimalP2PAndReward(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	seller, buyer := p2pSetupWallets()
	router := setupRouter()
	// P2P com quantidade quebrada: 1.89000 ECO por 1 USD.
	body := `{"from":"` + seller + `","to":"` + buyer + `","amount":1.89,"session_token":"tok_seller","is_p2p":true,"p2p_usd":1}`
	req := httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(body))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("P2P decimal falhou: %d %s", rec.Code, rec.Body.String())
	}
	stateMu.Lock()
	stats := p2pMarketStatsLocked(time.Now().Unix())
	tradeAmount := state.P2PTrades[0].AmountECO
	stateMu.Unlock()
	if tradeAmount != 189000 {
		t.Fatalf("negociação deveria guardar 1.89000 ECO, guardou %s", tradeAmount)
	}
	if price := stats["price_usd"].(float64); price < 0.529 || price > 0.530 {
		t.Fatalf("preço esperado ~0.5291 USD/ECO, obtido %v", price)
	}
	// Recompensa decimal exata nos halvings: 50, 25, 12.50000, 6.25000, 0.
	stateMu.Lock()
	defer stateMu.Unlock()
	genesis := state.Blockchain[0].Timestamp
	_ = genesis
	// Simula passagem de tempo mexendo no gênesis.
	for i, want := range []EcoAmount{5000000, 2500000, 1250000, 625000, 0} {
		state.Blockchain[0].Timestamp = time.Now().Unix() - int64(i)*HALVING_INTERVAL - 10
		if got := getCurrentBlockReward(); got != want {
			t.Fatalf("halving %d: recompensa esperada %s, obtida %s", i, want, got)
		}
	}
}

func TestOldMinerPayloadStillWorks(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	router := setupRouter()
	// /mine/work: "reward" continua inteiro para o minerador antigo.
	req := httptest.NewRequest(http.MethodGet, "/mine/work?address="+ADMIN_WALLET_ADDR, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var work map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &work); err != nil {
		t.Fatal(err)
	}
	var legacyReward uint64
	if err := json.Unmarshal(work["reward"], &legacyReward); err != nil || legacyReward != 50 {
		t.Fatalf("reward legado deveria ser inteiro 50: %s (%v)", work["reward"], err)
	}
	if string(work["reward_eco"]) != "50" || string(work["reward_units"]) != `"5000000"` {
		t.Fatalf("reward exato ausente: eco=%s units=%s", work["reward_eco"], work["reward_units"])
	}
	// Payload antigo de submit (sem nenhum campo novo) minera e recebe.
	minerAddr := "ECO_oldminer00000000000001"
	stateMu.Lock()
	state.Wallets[minerAddr] = &Wallet{Address: minerAddr, Name: "Minerador Antigo"}
	prevHash := state.Blockchain[len(state.Blockchain)-1].Hash
	diff := getNetworkDifficultyLocked()
	stateMu.Unlock()
	now := time.Now().Unix()
	nonce, hash := solvePoWForTest(1, prevHash, minerAddr, now, diff)
	payload, _ := json.Marshal(map[string]interface{}{
		"address": minerAddr, "index": 1, "prev_hash": prevHash,
		"timestamp": now, "nonce": nonce, "hash": hash, "hashrate": 1000,
	})
	req2 := httptest.NewRequest(http.MethodPost, "/mine/submit", bytes.NewReader(payload))
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("minerador antigo deveria minerar: %d %s", rec2.Code, rec2.Body.String())
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	if state.Wallets[minerAddr].Balance != EcoAmount(50*ECO_SCALE) {
		t.Fatalf("recompensa do minerador antigo: %s", state.Wallets[minerAddr].Balance)
	}
}

func TestDBPathEnvBackupRotationAndAdminEndpoints(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("ECOPACTO_DB_PATH", filepath.Join(tmpDir, "volume", "blockchain.db"))
	dbPathOverride = ""
	if dbPath() != filepath.Join(tmpDir, "volume", "blockchain.db") {
		t.Fatalf("ECOPACTO_DB_PATH ignorado: %s", dbPath())
	}
	t.Setenv("ECOPACTO_DB_PATH", "")
	t.Setenv("DATA_DIR", filepath.Join(tmpDir, "data2"))
	if dbPath() != filepath.Join(tmpDir, "data2", DB_FILE) {
		t.Fatalf("DATA_DIR ignorado: %s", dbPath())
	}
	t.Setenv("DATA_DIR", "")
	dbPathOverride = filepath.Join(tmpDir, "volume", "blockchain.db")
	defer func() { dbPathOverride = "" }()
	lastBackupAt = time.Time{}
	stateMu.Lock()
	activeMiners = make(map[string]MinerActivity)
	initSystem() // cria pasta pai + banco + backup
	stateMu.Unlock()
	if _, err := os.Stat(dbPathOverride); err != nil {
		t.Fatalf("banco não criado no caminho do volume: %v", err)
	}
	// Rotação: força 25 backups, mantém 20.
	for i := 0; i < 25; i++ {
		writeBackup([]byte("{}"), true)
	}
	entries, err := os.ReadDir(filepath.Join(tmpDir, "volume", "backups"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != backupKeep {
		t.Fatalf("rotação deveria manter %d backups, manteve %d", backupKeep, len(entries))
	}
	// Endpoints admin: sem chave 401, com chave baixa e restaura.
	origAdminKey := ADMIN_KEY_VAL
	ADMIN_KEY_VAL = "chave-de-teste-admin"
	defer func() { ADMIN_KEY_VAL = origAdminKey }()
	router := setupRouter()
	req := httptest.NewRequest(http.MethodGet, "/admin/backup", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("backup sem chave deveria ser 401, foi %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/admin/backup", nil)
	req.Header.Set("X-Admin-Key", ADMIN_KEY_VAL)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), ADMIN_WALLET_ADDR) {
		t.Fatalf("backup admin falhou: %d", rec.Code)
	}
	backupData := rec.Body.Bytes()
	// Apaga uma carteira e restaura: ela volta.
	stateMu.Lock()
	state.Wallets["ECO_temp"] = &Wallet{Address: "ECO_temp", Balance: 189000}
	saveState()
	stateMu.Unlock()
	req = httptest.NewRequest(http.MethodPost, "/admin/restore", bytes.NewReader(backupData))
	req.Header.Set("X-Admin-Key", ADMIN_KEY_VAL)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore admin falhou: %d %s", rec.Code, rec.Body.String())
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	if state.Wallets["ECO_temp"] != nil {
		t.Fatalf("restore deveria voltar ao estado do backup")
	}
	if state.Wallets[ADMIN_WALLET_ADDR].Balance != 0 {
		t.Fatalf("saldo admin após restore deveria ser 0 (sem reserva): %s", state.Wallets[ADMIN_WALLET_ADDR].Balance)
	}
}

func TestLoginSomenteGoogleEAdminSemEnv(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	router := setupRouter()

	// Login só por e-mail (comum e master) e com admin_key no corpo: 401,
	// sem criar carteira nem sessão.
	for _, body := range []string{
		`{"email":"novo@exemplo.com","name":"Novo"}`,
		`{"email":"` + "dono@exemplo.com" + `","name":"Master"}`,
		`{"email":"` + "dono@exemplo.com" + `","name":"Master","admin_key":"qualquer"}`,
		`{"email":"novo@exemplo.com","name":"Novo","credential":"token-invalido"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(body))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("login sem Google válido deveria ser 401, foi %d (%s)", rec.Code, body)
		}
	}
	stateMu.Lock()
	if _, exists := state.Emails["novo@exemplo.com"]; exists {
		t.Fatalf("login recusado não pode criar carteira")
	}
	if state.Wallets[ADMIN_WALLET_ADDR].SessionToken != "" {
		t.Fatalf("login recusado não pode criar sessão admin")
	}
	stateMu.Unlock()

	// Admin sem ADMIN_KEY no ambiente: desativado (401) mesmo mandando chave.
	origAdminKey := ADMIN_KEY_VAL
	defer func() { ADMIN_KEY_VAL = origAdminKey }()
	ADMIN_KEY_VAL = ""
	for _, path := range []string{"/admin/backup"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Admin-Key", "qualquer-chave")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("admin sem env deveria estar desativado (401), foi %d", rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/restore", strings.NewReader("{}"))
	req.Header.Set("X-Admin-Key", "qualquer-chave")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("restore sem env deveria estar desativado (401), foi %d", rec.Code)
	}

	// Admin com ADMIN_KEY definida: chave certa funciona, errada não.
	ADMIN_KEY_VAL = "chave-de-teste-admin"
	req = httptest.NewRequest(http.MethodGet, "/admin/backup", nil)
	req.Header.Set("X-Admin-Key", "errada")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("admin com chave errada deveria ser 401, foi %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/admin/backup", nil)
	req.Header.Set("X-Admin-Key", "chave-de-teste-admin")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin com chave certa deveria ser 200, foi %d", rec.Code)
	}
}

func TestPerfilEChaveRecuperacao12Palavras(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	handler := setupRouter()
	limiter = &rateLimiter{clients: make(map[string][]int64)}
	pendingRecoveryKeys = make(map[string]*pendingRecoveryKey)
	recoveryAttempts = make(map[string]struct {
		Count       int
		LockedUntil int64
	})

	addr := "ECO_perfil0000000000000001"
	other := "ECO_perfil0000000000000002"
	stateMu.Lock()
	state.Wallets[addr] = &Wallet{Address: addr, Balance: EcoAmount(10 * ECO_SCALE), Email: "velho@exemplo.com", Name: "Antigo", SessionToken: "tok_perfil", TokenExpiry: time.Now().Unix() + 3600}
	state.Wallets[other] = &Wallet{Address: other, Email: "outro@exemplo.com", Name: "Outro", SessionToken: "tok_outro", TokenExpiry: time.Now().Unix() + 3600}
	state.Emails["velho@exemplo.com"] = addr
	state.Emails["outro@exemplo.com"] = other
	stateMu.Unlock()

	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Perfil: nome com HTML sanitizado, só o próprio edita.
	rec := post("/profile", `{"address":"`+addr+`","session_token":"tok_perfil","name":"<b>Manoel</b> Teste"}`)
	if rec.Code != 200 || state.Wallets[addr].Name != "bManoel/b Teste" {
		t.Fatalf("perfil nome sanitizado: code=%d nome=%q", rec.Code, state.Wallets[addr].Name)
	}
	rec = post("/profile", `{"address":"`+other+`","session_token":"tok_perfil","name":"Invasor"}`)
	if rec.Code != 401 || state.Wallets[other].Name != "Outro" {
		t.Fatalf("editar perfil de outro deveria recusar: code=%d", rec.Code)
	}
	// Foto grande recusada; foto pequena válida aceita.
	bigPhoto := "data:image/png;base64," + strings.Repeat("QUJD", 30000)
	rec = post("/profile", `{"address":"`+addr+`","session_token":"tok_perfil","name":"Manoel","photo_set":true,"photo":"`+bigPhoto+`"}`)
	if rec.Code != 400 {
		t.Fatalf("foto grande deveria recusar: code=%d", rec.Code)
	}
	// PNG 1x1 válido
	smallPhoto := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8Xw8AAwMCAO+ip1sAAAAASUVORK5CYII="
	rec = post("/profile", `{"address":"`+addr+`","session_token":"tok_perfil","name":"Manoel","photo_set":true,"photo":"`+smallPhoto+`"}`)
	if rec.Code != 200 || state.Wallets[addr].Photo != smallPhoto {
		t.Fatalf("foto pequena deveria aceitar: code=%d", rec.Code)
	}

	// Criar chave: 12 palavras, hash guardado não contém as palavras.
	rec = post("/recovery/create", `{"address":"`+addr+`","session_token":"tok_perfil"}`)
	if rec.Code != 200 {
		t.Fatalf("criar chave: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Words            []string `json:"words"`
		ConfirmPositions []int    `json:"confirm_positions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || len(created.Words) != 12 || len(created.ConfirmPositions) != 3 {
		t.Fatalf("chave deveria ter 12 palavras e 3 confirmações: %+v err=%v", created, err)
	}
	answers := make([]string, 3)
	for i, pos := range created.ConfirmPositions {
		answers[i] = created.Words[pos]
	}
	answersJSON, _ := json.Marshal(answers)
	rec = post("/recovery/confirm", `{"address":"`+addr+`","session_token":"tok_perfil","answers":`+string(answersJSON)+`}`)
	if rec.Code != 200 || state.Wallets[addr].RecoveryHash == "" {
		t.Fatalf("confirmar chave: code=%d", rec.Code)
	}
	stored := state.Wallets[addr].RecoverySalt + state.Wallets[addr].RecoveryHash
	for _, w := range created.Words {
		if len(w) > 3 && strings.Contains(stored, w) {
			t.Fatalf("hash guardado contém palavra da chave")
		}
	}
	// Segunda criação recusada.
	rec = post("/recovery/create", `{"address":"`+addr+`","session_token":"tok_perfil"}`)
	if rec.Code != 409 {
		t.Fatalf("recriar chave deveria recusar: code=%d", rec.Code)
	}

	// Recuperação errada recusa e conta tentativa; certa emite token.
	wrong := append([]string{}, created.Words...)
	wrong[0] = "palavraerrada"
	rec = post("/recovery/verify", `{"address":"`+addr+`","words":"`+strings.Join(wrong, " ")+`"}`)
	if rec.Code != 401 || recoveryAttempts[addr].Count != 1 {
		t.Fatalf("recuperação errada: code=%d tentativas=%d", rec.Code, recoveryAttempts[addr].Count)
	}
	rec = post("/recovery/verify", `{"address":"`+addr+`","words":"`+strings.Join(created.Words, " ")+`"}`)
	if rec.Code != 200 {
		t.Fatalf("recuperação certa: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var verified struct {
		RecoveryToken string `json:"recovery_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &verified); err != nil || verified.RecoveryToken == "" {
		t.Fatalf("token de recuperação ausente: %v", err)
	}

	// Vincular e-mail novo (Google simulado): troca o antigo, saldo intacto.
	origVerify := verifyGoogleCredentialFn
	verifyGoogleCredentialFn = func(string) (string, string, bool) { return "novo@exemplo.com", "Manoel", true }
	defer func() { verifyGoogleCredentialFn = origVerify }()
	rec = post("/recovery/link", `{"recovery_token":"`+verified.RecoveryToken+`","credential":"fake"}`)
	if rec.Code != 200 {
		t.Fatalf("vincular e-mail novo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if state.Emails["novo@exemplo.com"] != addr {
		t.Fatalf("e-mail novo não vinculado")
	}
	if _, exists := state.Emails["velho@exemplo.com"]; exists {
		t.Fatalf("e-mail antigo deveria sair")
	}
	if state.Wallets[addr].Balance != EcoAmount(10*ECO_SCALE) {
		t.Fatalf("saldo mudou na recuperação")
	}
}

func TestGerarChaveNovaRecuperacao(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	handler := setupRouter()
	limiter = &rateLimiter{clients: make(map[string][]int64)}
	pendingRecoveryKeys = make(map[string]*pendingRecoveryKey)
	recoveryAttempts = make(map[string]struct {
		Count       int
		LockedUntil int64
	})

	addr := "ECO_chavenova000000000001"
	stateMu.Lock()
	state.Wallets[addr] = &Wallet{Address: addr, Balance: EcoAmount(10 * ECO_SCALE), Email: "dono@exemplo.com", Name: "Dono", SessionToken: "tok_dono", TokenExpiry: time.Now().Unix() + 3600}
	state.Emails["dono@exemplo.com"] = addr
	stateMu.Unlock()

	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	type keyResp struct {
		Words            []string `json:"words"`
		ConfirmPositions []int    `json:"confirm_positions"`
	}
	confirm := func(k keyResp) {
		answers := make([]string, 3)
		for i, pos := range k.ConfirmPositions {
			answers[i] = k.Words[pos]
		}
		answersJSON, _ := json.Marshal(answers)
		rec := post("/recovery/confirm", `{"address":"`+addr+`","session_token":"tok_dono","answers":`+string(answersJSON)+`}`)
		if rec.Code != 200 {
			t.Fatalf("confirmar chave: code=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	// Chave antiga criada e confirmada.
	rec := post("/recovery/create", `{"address":"`+addr+`","session_token":"tok_dono"}`)
	if rec.Code != 200 {
		t.Fatalf("criar chave antiga: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var oldKey keyResp
	if err := json.Unmarshal(rec.Body.Bytes(), &oldKey); err != nil || len(oldKey.Words) != 12 {
		t.Fatalf("chave antiga inválida: %v", err)
	}
	confirm(oldKey)
	oldHash := state.Wallets[addr].RecoveryHash

	// Google simulado: credencial decide o e-mail.
	origVerify := verifyGoogleCredentialFn
	verifyGoogleCredentialFn = func(cred string) (string, string, bool) {
		switch cred {
		case "fake-dono":
			return "dono@exemplo.com", "Dono", true
		case "fake-outro":
			return "outro@exemplo.com", "Outro", true
		}
		return "", "", false
	}
	defer func() { verifyGoogleCredentialFn = origVerify }()

	// Sem Google fresco: recusado, hash intacto.
	rec = post("/recovery/regenerate", `{"address":"`+addr+`","session_token":"tok_dono"}`)
	if rec.Code != 401 || state.Wallets[addr].RecoveryHash != oldHash {
		t.Fatalf("regenerar sem Google deveria recusar 401: code=%d", rec.Code)
	}
	// Google de outro e-mail: recusado, hash intacto.
	rec = post("/recovery/regenerate", `{"address":"`+addr+`","session_token":"tok_dono","credential":"fake-outro"}`)
	if rec.Code != 403 || state.Wallets[addr].RecoveryHash != oldHash {
		t.Fatalf("regenerar com outro e-mail deveria recusar 403: code=%d", rec.Code)
	}
	// Google do dono: gera chave nova pendente.
	rec = post("/recovery/regenerate", `{"address":"`+addr+`","session_token":"tok_dono","credential":"fake-dono"}`)
	if rec.Code != 200 {
		t.Fatalf("regenerar com dono: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var newKey keyResp
	if err := json.Unmarshal(rec.Body.Bytes(), &newKey); err != nil || len(newKey.Words) != 12 || len(newKey.ConfirmPositions) != 3 {
		t.Fatalf("chave nova inválida: %v", err)
	}
	if strings.Join(newKey.Words, " ") == strings.Join(oldKey.Words, " ") {
		t.Fatalf("chave nova igual à antiga")
	}
	// Antes de confirmar, a antiga ainda vale na recuperação.
	if state.Wallets[addr].RecoveryHash != oldHash {
		t.Fatalf("hash trocou antes da confirmação")
	}
	rec = post("/recovery/verify", `{"address":"`+addr+`","words":"`+strings.Join(oldKey.Words, " ")+`"}`)
	if rec.Code != 200 {
		t.Fatalf("chave antiga deveria valer até confirmar a nova: code=%d", rec.Code)
	}
	// Confirmou a nova: antiga deixa de valer, nova aceita.
	confirm(newKey)
	if state.Wallets[addr].RecoveryHash == oldHash {
		t.Fatalf("hash não trocou após confirmar a nova")
	}
	rec = post("/recovery/verify", `{"address":"`+addr+`","words":"`+strings.Join(oldKey.Words, " ")+`"}`)
	if rec.Code != 401 {
		t.Fatalf("chave antiga deveria recusar após a troca: code=%d", rec.Code)
	}
	rec = post("/recovery/verify", `{"address":"`+addr+`","words":"`+strings.Join(newKey.Words, " ")+`"}`)
	if rec.Code != 200 {
		t.Fatalf("chave nova deveria aceitar na recuperação: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// Saldo, endereço e e-mail intactos: a chave é só a porta.
	w := state.Wallets[addr]
	if w.Balance != EcoAmount(10*ECO_SCALE) || w.Address != addr || state.Emails["dono@exemplo.com"] != addr {
		t.Fatalf("saldo/endereço/e-mail mudaram ao gerar chave nova")
	}
}

// Migração schema v3: banco igual ao real (reserva de 10B misturada com
// o minerado na carteira admin) perde só a reserva; o minerado fica.
func TestMigracaoRemoveReservaPreservaMinerado(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	stateMu.Lock()
	defer stateMu.Unlock()
	// Simula o banco antigo: schema 2, admin com 10B + 40 minerados,
	// outra carteira com 20 minerados.
	state.SchemaVersion = 2
	state.Wallets[ADMIN_WALLET_ADDR].Balance = LEGACY_ADMIN_RESERVE + EcoAmount(40*ECO_SCALE)
	state.Wallets["ECO_outro"] = &Wallet{Address: "ECO_outro", Balance: EcoAmount(20 * ECO_SCALE)}
	enforceTokenomicsCap()
	if got := state.Wallets[ADMIN_WALLET_ADDR].Balance; got != EcoAmount(40*ECO_SCALE) {
		t.Fatalf("admin deveria ficar só com os 40 minerados, ficou %s", got)
	}
	if got := state.Wallets["ECO_outro"].Balance; got != EcoAmount(20*ECO_SCALE) {
		t.Fatalf("saldo de terceiro não pode mudar: %s", got)
	}
	syncTokenomicsTotalsLocked()
	if state.Tokenomics.CirculatingSupply != EcoAmount(60*ECO_SCALE) || state.Tokenomics.TotalSupply != EcoAmount(60*ECO_SCALE) {
		t.Fatalf("supply deveria ser só o minerado (60): circ=%s total=%s", state.Tokenomics.CirculatingSupply, state.Tokenomics.TotalSupply)
	}
	if state.Tokenomics.MaxSupply != EcoAmount(30000000000*ECO_SCALE) {
		t.Fatalf("teto deveria ser 30B: %s", state.Tokenomics.MaxSupply)
	}
	// Rodar a migração de novo não subtrai outra vez.
	enforceTokenomicsCap()
	if got := state.Wallets[ADMIN_WALLET_ADDR].Balance; got != EcoAmount(40*ECO_SCALE) {
		t.Fatalf("migração repetida não pode subtrair de novo: %s", got)
	}
	// Saldo admin abaixo da reserva (só minerado) não é tocado.
	state.SchemaVersion = 2
	state.Wallets[ADMIN_WALLET_ADDR].Balance = EcoAmount(40 * ECO_SCALE)
	enforceTokenomicsCap()
	if got := state.Wallets[ADMIN_WALLET_ADDR].Balance; got != EcoAmount(40*ECO_SCALE) {
		t.Fatalf("saldo só minerado não pode sumir: %s", got)
	}
}

// Download do minerador CLI: o pacote vai embutido no binário do
// servidor (go:embed), porque a imagem final da Railway não leva as
// pastas do repositório. Com executável Windows válido, entrega zip
// com minerador.exe, minerador.bat, config.json e LEIA-ME.txt; com o
// marcador de texto do repositório, responde 404 (nunca o launcher
// antigo).
func TestDownloadMineradorCLI(t *testing.T) {
	if _, err := mineradorCLIZip([]byte("marcador")); err == nil {
		t.Fatal("executável inválido deveria recusar o pacote")
	}
	data, err := mineradorCLIZip([]byte("MZ-executavel-de-teste"))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range zr.File {
		got[f.Name] = true
	}
	for _, want := range []string{"minerador.exe", "minerador.bat", "config.json", "LEIA-ME.txt"} {
		if !got[want] {
			t.Fatalf("pacote sem %s (tem %v)", want, got)
		}
	}
	if got["bin/ecopacto-launcher.exe"] {
		t.Fatal("pacote CLI não pode conter o launcher antigo")
	}

	cleanup := setupIsolatedState(t)
	defer cleanup()
	router := setupRouter()
	req := httptest.NewRequest(http.MethodGet, "/download-launcher?os=windows-cli", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	// No repositório o embutido é marcador (404); no build da Railway
	// é o executável real (200 com o zip). Qualquer outro resultado,
	// ou o launcher antigo, é erro.
	switch rec.Code {
	case http.StatusNotFound:
		if !strings.Contains(rec.Body.String(), "não está disponível") {
			t.Fatalf("404 com mensagem errada: %s", rec.Body.String())
		}
	case http.StatusOK:
		if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "ecopacto-minerador-cli-windows.zip") {
			t.Fatalf("nome do pacote errado: %s", cd)
		}
	default:
		t.Fatalf("download CLI respondeu %d: %s", rec.Code, rec.Body.String())
	}
}

// Login pelas 12 palavras (2026-12-21): cadastro novo nasce das
// palavras, conta antiga do Google migra para a MESMA carteira,
// frase errada é genérica com bloqueio, e o token de aparelho do
// login local é revogável/expirável sem guardar segredo em claro.
func TestLogin12PalavrasCadastroMigracaoETokenAparelho(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	handler := setupRouter()
	limiter = &rateLimiter{clients: make(map[string][]int64)}
	pendingRegistrations = make(map[string]*pendingRegistration)
	pendingRecoveryKeys = make(map[string]*pendingRecoveryKey)
	recoveryAttempts = make(map[string]struct {
		Count       int
		LockedUntil int64
	})
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	type wordsResp struct {
		PendingID        string   `json:"pending_id"`
		Address          string   `json:"address"`
		Words            []string `json:"words"`
		ConfirmPositions []int    `json:"confirm_positions"`
	}
	answersFor := func(k wordsResp) string {
		answers := make([]string, len(k.ConfirmPositions))
		for i, pos := range k.ConfirmPositions {
			answers[i] = k.Words[pos]
		}
		b, _ := json.Marshal(answers)
		return string(b)
	}

	// Cadastro novo: start não cria carteira; confirm errado não cria;
	// confirm certo cria com saldo zero e hash (sem palavras em claro).
	rec := post("/auth/register/start", `{}`)
	if rec.Code != 200 {
		t.Fatalf("register start: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var reg wordsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &reg); err != nil || len(reg.Words) != 12 || reg.Address == "" || reg.PendingID == "" {
		t.Fatalf("register start inválido: %+v err=%v", reg, err)
	}
	if state.Wallets[reg.Address] != nil {
		t.Fatalf("carteira não pode existir antes da confirmação")
	}
	rec = post("/auth/register/confirm", `{"pending_id":"`+reg.PendingID+`","answers":["errada","errada","errada"]}`)
	if rec.Code != 400 || state.Wallets[reg.Address] != nil {
		t.Fatalf("confirm errado não pode criar carteira: code=%d", rec.Code)
	}
	rec = post("/auth/register/confirm", `{"pending_id":"`+reg.PendingID+`","answers":`+answersFor(reg)+`}`)
	if rec.Code != 200 {
		t.Fatalf("register confirm: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var session struct {
		Address      string `json:"address"`
		SessionToken string `json:"session_token"`
		HasRecovery  bool   `json:"has_recovery"`
		IsNewWallet  bool   `json:"is_new_wallet"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &session); err != nil || session.Address != reg.Address || session.SessionToken == "" || !session.HasRecovery || !session.IsNewWallet {
		t.Fatalf("sessão do cadastro inválida: %+v err=%v", session, err)
	}
	stored, _ := json.Marshal(state.Wallets[reg.Address])
	if strings.Contains(string(stored), strings.Join(reg.Words, " ")) {
		t.Fatalf("palavras em claro não podem persistir")
	}

	// Frase errada: 401 genérico (igual para endereço inexistente).
	wrong := append([]string{}, reg.Words...)
	wrong[0] = "palavraerrada"
	recWrong := post("/auth/phrase-login", `{"address":"`+reg.Address+`","words":"`+strings.Join(wrong, " ")+`"}`)
	recGhost := post("/auth/phrase-login", `{"address":"ECO_inexistente00000000000","words":"`+strings.Join(wrong, " ")+`"}`)
	if recWrong.Code != 401 || recGhost.Code != 401 || recWrong.Body.String() != recGhost.Body.String() {
		t.Fatalf("erro de frase deve ser genérico: %d/%d %q vs %q", recWrong.Code, recGhost.Code, recWrong.Body.String(), recGhost.Body.String())
	}

	// Token de aparelho: cadastra, confere sessão, recadastrar revoga
	// o anterior, revogar mata o atual.
	rec = post("/auth/device-token", `{"address":"`+reg.Address+`","session_token":"`+session.SessionToken+`"}`)
	if rec.Code != 200 {
		t.Fatalf("device token: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var dev1 struct {
		DeviceToken string `json:"device_token"`
		TokenExpiry int64  `json:"token_expiry"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dev1); err != nil || !strings.HasPrefix(dev1.DeviceToken, "eco_dev_") || dev1.TokenExpiry <= time.Now().Unix() {
		t.Fatalf("device token inválido: %+v err=%v", dev1, err)
	}
	stored, _ = json.Marshal(state.Wallets[reg.Address])
	if strings.Contains(string(stored), dev1.DeviceToken) {
		t.Fatalf("token de aparelho em claro não pode persistir")
	}
	rec = post("/auth/session", `{"address":"`+reg.Address+`","session_token":"`+dev1.DeviceToken+`"}`)
	if rec.Code != 200 {
		t.Fatalf("sessão com token de aparelho: code=%d", rec.Code)
	}
	rec = post("/auth/device-token", `{"address":"`+reg.Address+`","session_token":"`+dev1.DeviceToken+`"}`)
	var dev2 struct {
		DeviceToken string `json:"device_token"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &dev2) != nil || dev2.DeviceToken == "" || dev2.DeviceToken == dev1.DeviceToken {
		t.Fatalf("recadastrar token: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = post("/auth/session", `{"address":"`+reg.Address+`","session_token":"`+dev1.DeviceToken+`"}`)
	if rec.Code != 401 {
		t.Fatalf("token anterior deveria estar revogado: code=%d", rec.Code)
	}
	rec = post("/auth/device-token/revoke", `{"address":"`+reg.Address+`","session_token":"`+dev2.DeviceToken+`"}`)
	if rec.Code != 200 {
		t.Fatalf("revogar token: code=%d", rec.Code)
	}
	rec = post("/auth/session", `{"address":"`+reg.Address+`","session_token":"`+dev2.DeviceToken+`"}`)
	if rec.Code != 401 {
		t.Fatalf("token revogado não pode abrir sessão: code=%d", rec.Code)
	}

	// Migração Google: conta antiga com saldo entra pelo Google, cria
	// as palavras na MESMA conta e depois entra pelas palavras no
	// mesmo endereço/saldo — nunca numa carteira nova vazia.
	origVerify := verifyGoogleCredentialFn
	verifyGoogleCredentialFn = func(string) (string, string, bool) { return "antigo@exemplo.com", "Antigo", true }
	defer func() { verifyGoogleCredentialFn = origVerify }()
	oldAddr := "ECO_antigo0000000000000001"
	stateMu.Lock()
	state.Wallets[oldAddr] = &Wallet{Address: oldAddr, Balance: EcoAmount(8890 * ECO_SCALE), Email: "antigo@exemplo.com", Name: "Antigo"}
	state.Emails["antigo@exemplo.com"] = oldAddr
	stateMu.Unlock()
	rec = post("/login", `{"email":"antigo@exemplo.com","name":"Antigo","credential":"fake"}`)
	if rec.Code != 200 {
		t.Fatalf("login Google migração: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var googleSession struct {
		Address      string `json:"address"`
		BalanceUnits string `json:"balance_units"`
		SessionToken string `json:"session_token"`
		HasRecovery  bool   `json:"has_recovery"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &googleSession); err != nil || googleSession.Address != oldAddr || googleSession.BalanceUnits != "889000000" || googleSession.HasRecovery {
		t.Fatalf("migração deveria cair na mesma conta com saldo: %+v err=%v", googleSession, err)
	}
	// Sem palavras confirmadas, nome/senha local não cadastra.
	rec = post("/auth/device-token", `{"address":"`+oldAddr+`","session_token":"`+googleSession.SessionToken+`"}`)
	if rec.Code != 409 {
		t.Fatalf("token de aparelho antes das palavras deveria recusar: code=%d", rec.Code)
	}
	rec = post("/recovery/create", `{"address":"`+oldAddr+`","session_token":"`+googleSession.SessionToken+`"}`)
	var created wordsResp
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &created) != nil || len(created.Words) != 12 {
		t.Fatalf("criar palavras na migração: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = post("/recovery/confirm", `{"address":"`+oldAddr+`","session_token":"`+googleSession.SessionToken+`","answers":`+answersFor(created)+`}`)
	if rec.Code != 200 {
		t.Fatalf("confirmar palavras na migração: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = post("/auth/phrase-login", `{"address":"`+oldAddr+`","words":"`+strings.Join(created.Words, " ")+`"}`)
	if rec.Code != 200 {
		t.Fatalf("login pelas palavras pós-migração: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var phraseSession struct {
		Address      string `json:"address"`
		BalanceUnits string `json:"balance_units"`
		SessionToken string `json:"session_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &phraseSession); err != nil || phraseSession.Address != oldAddr || phraseSession.BalanceUnits != "889000000" {
		t.Fatalf("login pelas palavras deveria manter conta e saldo: %+v err=%v", phraseSession, err)
	}
	// Gerar palavras novas provando as atuais (sem Google) funciona e,
	// ao confirmar, revoga o login local anterior.
	rec = post("/auth/device-token", `{"address":"`+oldAddr+`","session_token":"`+phraseSession.SessionToken+`"}`)
	var devOld struct {
		DeviceToken string `json:"device_token"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &devOld) != nil {
		t.Fatalf("token de aparelho pós-migração: code=%d", rec.Code)
	}
	rec = post("/recovery/regenerate", `{"address":"`+oldAddr+`","session_token":"`+phraseSession.SessionToken+`","words":"`+strings.Join(created.Words, " ")+`"}`)
	var regenerated wordsResp
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &regenerated) != nil || len(regenerated.Words) != 12 {
		t.Fatalf("regenerar provando palavras atuais: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = post("/recovery/confirm", `{"address":"`+oldAddr+`","session_token":"`+phraseSession.SessionToken+`","answers":`+answersFor(regenerated)+`}`)
	if rec.Code != 200 {
		t.Fatalf("confirmar palavras novas: code=%d", rec.Code)
	}
	rec = post("/auth/session", `{"address":"`+oldAddr+`","session_token":"`+devOld.DeviceToken+`"}`)
	if rec.Code != 401 {
		t.Fatalf("palavras novas devem revogar login local anterior: code=%d", rec.Code)
	}
	rec = post("/auth/phrase-login", `{"address":"`+oldAddr+`","words":"`+strings.Join(created.Words, " ")+`"}`)
	if rec.Code != 401 {
		t.Fatalf("palavras antigas não podem valer após confirmar as novas: code=%d", rec.Code)
	}

	// Bloqueio após 5 erros seguidos no mesmo endereço.
	for i := 0; i < 5; i++ {
		post("/auth/phrase-login", `{"address":"`+reg.Address+`","words":"`+strings.Join(wrong, " ")+`"}`)
	}
	rec = post("/auth/phrase-login", `{"address":"`+reg.Address+`","words":"`+strings.Join(reg.Words, " ")+`"}`)
	if rec.Code != 429 {
		t.Fatalf("após 5 erros deveria bloquear temporariamente: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// Login SÓ com as 12 palavras, sem endereço (pedido do Manoel):
// carteira nova (com índice), carteira antiga sem índice (fallback
// + backfill), frase errada genérica e bloqueio por IP.
func TestLoginSoCom12PalavrasSemEndereco(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	handler := setupRouter()
	limiter = &rateLimiter{clients: make(map[string][]int64)}
	pendingRegistrations = make(map[string]*pendingRegistration)
	pendingRecoveryKeys = make(map[string]*pendingRecoveryKey)
	recoveryAttempts = make(map[string]struct {
		Count       int
		LockedUntil int64
	})
	phraseOnlyAttempts = make(map[string]struct {
		Count       int
		LockedUntil int64
	})
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	type wordsResp struct {
		PendingID        string   `json:"pending_id"`
		Address          string   `json:"address"`
		Words            []string `json:"words"`
		ConfirmPositions []int    `json:"confirm_positions"`
	}
	answersFor := func(k wordsResp) string {
		answers := make([]string, len(k.ConfirmPositions))
		for i, pos := range k.ConfirmPositions {
			answers[i] = k.Words[pos]
		}
		b, _ := json.Marshal(answers)
		return string(b)
	}
	loginWords := func(words []string) *httptest.ResponseRecorder {
		return post("/auth/phrase-login", `{"words":"`+strings.Join(words, " ")+`"}`)
	}

	// Carteira nova nasce com índice; entra só com as palavras.
	rec := post("/auth/register/start", `{}`)
	var reg wordsResp
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &reg) != nil {
		t.Fatalf("register start: code=%d", rec.Code)
	}
	rec = post("/auth/register/confirm", `{"pending_id":"`+reg.PendingID+`","answers":`+answersFor(reg)+`}`)
	if rec.Code != 200 {
		t.Fatalf("register confirm: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if state.Wallets[reg.Address].RecoveryIndex == "" {
		t.Fatalf("carteira nova deveria nascer com índice da frase")
	}
	rec = loginWords(reg.Words)
	var sess struct {
		Address      string `json:"address"`
		SessionToken string `json:"session_token"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &sess) != nil || sess.Address != reg.Address || sess.SessionToken == "" {
		t.Fatalf("login só com palavras (nova): code=%d body=%s", rec.Code, rec.Body.String())
	}
	// Nome/senha local só depois das palavras: com a sessão do login
	// pelas palavras, o token de aparelho cadastra.
	rec = post("/auth/device-token", `{"address":"`+reg.Address+`","session_token":"`+sess.SessionToken+`"}`)
	if rec.Code != 200 {
		t.Fatalf("token de aparelho depois das palavras: code=%d", rec.Code)
	}

	// Carteira antiga (frase criada antes do índice, como a do
	// Manoel): fallback acha, entra no mesmo saldo e grava o índice.
	oldAddr := "ECO_antiga000000000000001"
	oldWords := []string{"sol", "lua", "mar", "rio", "ceu", "terra", "fogo", "vento", "chuva", "neve", "pedra", "flor"}
	salt := "0123456789abcdef0123456789abcdef"
	stateMu.Lock()
	state.Wallets[oldAddr] = &Wallet{
		Address: oldAddr, Balance: EcoAmount(8890 * ECO_SCALE),
		Email: "antiga@exemplo.com", Name: "Antiga",
		RecoverySalt: salt,
		RecoveryHash: hashRecoveryWords(salt, normalizeRecoveryWords(oldWords)),
		// sem RecoveryIndex de propósito
	}
	state.Emails["antiga@exemplo.com"] = oldAddr
	stateMu.Unlock()
	rec = loginWords(oldWords)
	var oldSess struct {
		Address      string `json:"address"`
		BalanceUnits string `json:"balance_units"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &oldSess) != nil || oldSess.Address != oldAddr || oldSess.BalanceUnits != "889000000" {
		t.Fatalf("login só com palavras (antiga): code=%d body=%s", rec.Code, rec.Body.String())
	}
	if state.Wallets[oldAddr].RecoveryIndex == "" {
		t.Fatalf("fallback deveria gravar o índice para as próximas")
	}
	// Segunda vez já vai pelo índice, mesmo resultado.
	if rec = loginWords(oldWords); rec.Code != 200 {
		t.Fatalf("segundo login só com palavras: code=%d", rec.Code)
	}

	// Frase errada: 401 genérico, sem revelar existência.
	wrong := append([]string{}, oldWords...)
	wrong[0] = "palavraerrada"
	recWrong := loginWords(wrong)
	recShort := post("/auth/phrase-login", `{"words":"sol lua mar"}`)
	if recWrong.Code != 401 || recShort.Code != 401 || recWrong.Body.String() != recShort.Body.String() {
		t.Fatalf("erro deve ser genérico: %d/%d %q vs %q", recWrong.Code, recShort.Code, recWrong.Body.String(), recShort.Body.String())
	}

	// Bloqueio por IP após 5 erros seguidos sem endereço.
	for i := 0; i < 4; i++ {
		loginWords(wrong)
	}
	rec = loginWords(oldWords)
	if rec.Code != 429 {
		t.Fatalf("após 5 erros deveria bloquear: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// Full node (fase 2, 2026-12-21): sincronizar blocos, anunciar presença,
// listar pares, repassar bloco pela mesma validação da mineração e
// baixar o pacote do node. Saldo/emissão/login não mudam.
func TestFullNodeEndpointsEPacote(t *testing.T) {
	if _, err := nodeZip([]byte("marcador")); err == nil {
		t.Fatal("executável inválido deveria recusar o pacote do node")
	}
	data, err := nodeZip([]byte("MZ-executavel-de-teste"))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range zr.File {
		got[f.Name] = true
	}
	for _, want := range []string{"ecopacto-node.exe", "node.bat", "config.json", "LEIA-ME.txt"} {
		if !got[want] {
			t.Fatalf("pacote do node sem %s (tem %v)", want, got)
		}
	}

	cleanup := setupIsolatedState(t)
	defer cleanup()
	router := setupRouter()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		return rec
	}

	// Sincronização: gênese disponível, paginação respeitada.
	rec := get("/node/blocks?from=0&limit=500")
	var blocksResp struct {
		Blocks []Block `json:"blocks"`
		Height int     `json:"height"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &blocksResp) != nil ||
		blocksResp.Height != 1 || len(blocksResp.Blocks) != 1 || blocksResp.Blocks[0].Index != 0 {
		t.Fatalf("/node/blocks: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = get("/node/blocks?from=1"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"blocks":[]`) {
		t.Fatalf("/node/blocks vazio: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Anúncio assinado e descoberta de pares; anúncio sem assinatura
	// ou com URL privada é recusado.
	annPub, annPriv, _ := ed25519.GenerateKey(nil)
	ann := nodePeer{
		NodeID: nodeIDForPublicKey(annPub), Height: 1, LatestBlock: 0,
		TipHash: "x", Timestamp: time.Now().Unix(),
		PublicKey: hex.EncodeToString(annPub),
	}
	ann.Signature = hex.EncodeToString(ed25519.Sign(annPriv, nodeAnnouncePayload(ann)))
	annJSON, _ := json.Marshal(ann)
	if rec = post("/node/announce", string(annJSON)); rec.Code != 200 {
		t.Fatalf("announce assinado: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = post("/node/announce", `{"node_id":"NODE_abc123","height":1,"tip_hash":"x"}`); rec.Code != 400 {
		t.Fatalf("announce sem assinatura deveria dar 400: %d", rec.Code)
	}
	annPrivada := ann
	annPrivada.PublicURL = "http://192.168.0.10:8090"
	annPrivada.Signature = hex.EncodeToString(ed25519.Sign(annPriv, nodeAnnouncePayload(annPrivada)))
	annPrivadaJSON, _ := json.Marshal(annPrivada)
	if rec = post("/node/announce", string(annPrivadaJSON)); rec.Code != 400 {
		t.Fatalf("announce com URL privada deveria dar 400: %d", rec.Code)
	}
	rec = get("/node/peers")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), ann.NodeID) {
		t.Fatalf("/node/peers: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// Chave pública de assinatura de transferência disponível p/ node.
	rec = get("/node/tx-pubkey")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), txSigningPublicKeyHex()) {
		t.Fatalf("/node/tx-pubkey: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if activeNodeCount() != 1 {
		t.Fatalf("active_nodes esperado 1, obtido %d", activeNodeCount())
	}
	rec = get("/network")
	if !strings.Contains(rec.Body.String(), `"active_nodes":1`) {
		t.Fatalf("/network sem active_nodes: %s", rec.Body.String())
	}

	// Bloco repassado com recompensa fora da regra: recusado, sem crédito.
	stateMu.Lock()
	genesisHash := state.Blockchain[0].Hash
	balanceBefore := state.Wallets[ADMIN_WALLET_ADDR].Balance
	stateMu.Unlock()
	bad, _ := json.Marshal(map[string]interface{}{"block": map[string]interface{}{
		"index": 1, "timestamp": time.Now().Unix(), "prev_hash": genesisHash,
		"hash": strings.Repeat("0", 64), "nonce": 1, "miner": ADMIN_WALLET_ADDR,
		"difficulty": BASE_DIFFICULTY, "reward": 999,
	}})
	if rec = post("/node/block", string(bad)); rec.Code != 400 {
		t.Fatalf("bloco com recompensa errada deveria dar 400: %d %s", rec.Code, rec.Body.String())
	}
	// Bloco já conhecido (gênese) responde ok sem duplicar.
	known, _ := json.Marshal(map[string]interface{}{"block": blocksResp.Blocks[0]})
	if rec = post("/node/block", string(known)); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"known":true`) {
		t.Fatalf("bloco conhecido: code=%d body=%s", rec.Code, rec.Body.String())
	}
	stateMu.Lock()
	if state.Wallets[ADMIN_WALLET_ADDR].Balance != balanceBefore || len(state.Blockchain) != 1 {
		t.Fatal("relay inválido mexeu em saldo ou cadeia")
	}
	stateMu.Unlock()

	// Bloco minerado de verdade repassado pelo node entra e credita,
	// com work_timestamp gravado para o node recalcular o hash.
	now := time.Now().Unix()
	nonce, hash := solvePoWForTest(1, genesisHash, ADMIN_WALLET_ADDR, now, BASE_DIFFICULTY)
	good, _ := json.Marshal(map[string]interface{}{"block": map[string]interface{}{
		"index": 1, "timestamp": now, "work_timestamp": now, "prev_hash": genesisHash,
		"hash": hash, "nonce": nonce, "miner": ADMIN_WALLET_ADDR,
		"difficulty": BASE_DIFFICULTY, "reward": 50,
	}})
	if rec = post("/node/block", string(good)); rec.Code != 200 {
		t.Fatalf("relay de bloco válido: code=%d body=%s", rec.Code, rec.Body.String())
	}
	stateMu.Lock()
	if len(state.Blockchain) != 2 || state.Blockchain[1].WorkTimestamp != now {
		t.Fatalf("bloco repassado não gravou work_timestamp: %+v", state.Blockchain)
	}
	if state.Wallets[ADMIN_WALLET_ADDR].Balance != balanceBefore+EcoAmount(50*ECO_SCALE) {
		t.Fatal("recompensa do bloco repassado não creditou")
	}
	stateMu.Unlock()

	// Download do node: marcador no repo = 404 honesto; build real = zip.
	rec = get("/download-node")
	switch rec.Code {
	case http.StatusNotFound:
		if !strings.Contains(rec.Body.String(), "não está disponível") {
			t.Fatalf("404 com mensagem errada: %s", rec.Body.String())
		}
	case http.StatusOK:
		if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "ecopacto-full-node-windows.zip") {
			t.Fatalf("nome do pacote do node errado: %s", cd)
		}
	default:
		t.Fatalf("/download-node respondeu %d", rec.Code)
	}
}

// IP do rate limit: X-Forwarded-For declarado pelo cliente é
// ignorado; na Railway vale o X-Real-IP sobrescrito pela borda.
func TestClientIPIgnoraForwardedForDeclarado(t *testing.T) {
	t.Setenv("ECOPACTO_TRUST_X_REAL_IP", "1")
	req := httptest.NewRequest(http.MethodGet, "/network", nil)
	req.RemoteAddr = "10.0.0.9:1234"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("X-Real-IP", "203.0.113.7")
	if got := getClientIP(req); got != "203.0.113.7" {
		t.Fatalf("IP deveria ser o X-Real-IP da borda, veio %s", got)
	}
	req.Header.Set("X-Real-IP", "nao-e-ip")
	if got := getClientIP(req); got != "10.0.0.9" {
		t.Fatalf("X-Real-IP inválido deveria cair na conexão, veio %s", got)
	}
}

// Transferência nova sai assinada pelo servidor; e-mails master só
// vêm do ambiente, sem nenhum fixo no código.
func TestTransferenciaAssinadaEMasterSoDoAmbiente(t *testing.T) {
	cleanup := setupIsolatedState(t)
	defer cleanup()
	if len(masterEmails()) != 0 && os.Getenv("MASTER_EMAILS") == "" {
		t.Fatalf("master sem variável de ambiente: %v", masterEmails())
	}
	t.Setenv("MASTER_EMAILS", "Dono@Exemplo.com, outro@exemplo.com")
	MASTER_EMAILS_VAL = ""
	if !isMasterEmail("dono@exemplo.com") || isMasterEmail("estranho@exemplo.com") {
		t.Fatal("masterEmails não leu do ambiente")
	}

	stateMu.Lock()
	from := state.Wallets[ADMIN_WALLET_ADDR]
	from.Balance = EcoAmount(100 * ECO_SCALE)
	from.SessionToken = "tok_assinatura"
	state.Wallets["ECO_destino_teste"] = &Wallet{Address: "ECO_destino_teste", Name: "Destino"}
	syncTokenomicsTotalsLocked()
	stateMu.Unlock()

	router := setupRouter()
	req := httptest.NewRequest(http.MethodPost, "/send",
		strings.NewReader(`{"from":"`+ADMIN_WALLET_ADDR+`","to":"ECO_destino_teste","amount":10,"session_token":"tok_assinatura"}`))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/send: code=%d body=%s", rec.Code, rec.Body.String())
	}
	stateMu.Lock()
	last := state.Blockchain[len(state.Blockchain)-1]
	stateMu.Unlock()
	if last.Miner != "NETWORK_TX" || last.Signature == "" {
		t.Fatalf("bloco de transferência sem assinatura: %+v", last)
	}
	pubHex := txSigningPublicKeyHex()
	pub, _ := hex.DecodeString(pubHex)
	sig, _ := hex.DecodeString(last.Signature)
	if !ed25519.Verify(ed25519.PublicKey(pub), txBlockSigningPayload(last), sig) {
		t.Fatal("assinatura do bloco de transferência não confere")
	}
}
