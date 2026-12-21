package main

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DB_FILE           = "blockchain.db"
	ADMIN_WALLET_ADDR = "ECO_2b44246bf6a15b6361379bed"
	GOOGLE_CLIENT_ID  = "161074446700-bdhlr0fn1v9k6b1ojilof968amnsot6o.apps.googleusercontent.com"
	// Valores quebrados: 1 ECO = 100000 unidades mínimas (5 casas decimais,
	// ex.: 1.89000 ECO). Internamente TODO valor monetário é inteiro em
	// unidades mínimas (EcoAmount); float nunca guarda saldo. Na API e no
	// banco, EcoAmount é escrito como decimal exato em ECO (10, 1.89).
	ECO_DECIMALS   = 5
	ECO_SCALE      = uint64(100000) // unidades mínimas por 1 ECO
	SCHEMA_VERSION = 3              // v2 = decimais (5 casas); v3 = nova emissão sem reserva admin
	// Nova emissão (decisão de Manoel em 2026-12-16, modelo próximo ao BTC):
	// teto de 30 bilhões, 50 ECO por bloco, bloco alvo a cada 10 minutos,
	// halving a cada 3 anos e NENHUMA reserva administrativa/pré-mineração.
	// A escassez vem do ritmo lento de emissão (7.200 ECO/dia no início);
	// o teto é o limite máximo que nunca pode ser ultrapassado.
	MAX_SUPPLY           = EcoAmount(30000000000 * ECO_SCALE) // 30 Bilhões ECO
	INITIAL_MINING_POOL  = MAX_SUPPLY                         // tudo sai por mineração
	INITIAL_BLOCK_REWARD = EcoAmount(50 * ECO_SCALE)          // 50 ECO por bloco
	HALVING_INTERVAL     = int64(3 * 365 * 24 * 3600)         // Redução a cada 3 anos
	TX_FEE_PERCENT       = uint64(2)                          // Taxa de transação: 2%
	BURN_PERCENT         = uint64(2)                          // Queima: 2%
	// Bloco alvo a cada 10 minutos: espera mínima de 9 minutos após o
	// bloco anterior + tempo alvo de resolução de 1 minuto. Assim o
	// espaçamento fica perto de 10 minutos mesmo com poucos ou muitos
	// mineradores, e a dificuldade ajusta a cada bloco (ver abaixo).
	BLOCK_INTERVAL_SEC   = int64(600) // Intervalo alvo entre blocos: 10 minutos
	MIN_BLOCK_WAIT_SEC   = int64(540) // Espera mínima após o bloco anterior: 9 minutos
	TARGET_SOLVE_SEC     = int64(60)  // Tempo alvo de resolução após a espera
	FAST_SOLVE_THRESHOLD = int64(30)  // < 30s: dificuldade sobe
	SLOW_SOLVE_THRESHOLD = int64(120) // > 120s: dificuldade desce
	// Reserva administrativa antiga (10 bilhões), removida na migração
	// para o schema v3. Só existe para a migração subtrair exatamente
	// esse valor do saldo admin, preservando o que foi minerado.
	LEGACY_ADMIN_RESERVE = EcoAmount(10000000000 * ECO_SCALE)
	BASE_DIFFICULTY      = uint64(4582120)      // Dificuldade inicial da rede
	MIN_DIFFICULTY       = uint64(500000)       // Piso mínimo de dificuldade
	MAX_DIFFICULTY       = uint64(100000000000) // Teto máximo de dificuldade
	// Preço consensual P2P: sem preço inventado. O valor nasce das
	// negociações registradas entre pessoas (ex.: 10 ECO por 1 USD).
	P2P_MIN_TRADES_FOR_REFERENCE = 3    // negociações p/ formar preço de referência
	P2P_PRICE_WINDOW_TRADES      = 50   // mediana das últimas N negociações
	P2P_MAX_STORED_TRADES        = 1000 // teto de negociações guardadas no estado
	P2P_MAX_TOTAL_USD            = 1e12 // sanidade do valor declarado
)

// EcoAmount é um valor em ECO guardado como inteiro de unidades mínimas
// (1 ECO = 100000 unidades). JSON: decimal exato em ECO ("10", "1.89",
// "0.00001"), aceitando número ou string na leitura. Banco antigo com
// saldos inteiros (ex.: 10) carrega como 10.00000 ECO automaticamente,
// sem multiplicar nem dividir errado — a migração é a própria leitura.
type EcoAmount uint64

func (a EcoAmount) Units() uint64 { return uint64(a) }

// EcoFloat é só para exibição/preço/market cap — nunca para saldo.
func (a EcoAmount) EcoFloat() float64 { return float64(a) / float64(ECO_SCALE) }

func (a EcoAmount) String() string {
	whole := uint64(a) / ECO_SCALE
	frac := uint64(a) % ECO_SCALE
	if frac == 0 {
		return strconv.FormatUint(whole, 10)
	}
	fracStr := strings.TrimRight(fmt.Sprintf("%05d", frac), "0")
	return fmt.Sprintf("%d.%s", whole, fracStr)
}

func (a EcoAmount) MarshalJSON() ([]byte, error) {
	return []byte(a.String()), nil
}

// ParseEcoAmount lê decimal exato com no máximo 5 casas ("1.89000",
// "1,89", "10"). Rejeita negativo, zero é tratado por quem chama,
// mais de 5 casas e qualquer formato ambíguo.
func ParseEcoAmount(text string) (EcoAmount, error) {
	text = strings.TrimSpace(strings.Replace(text, ",", ".", 1))
	if text == "" || strings.HasPrefix(text, "-") || strings.HasPrefix(text, "+") {
		return 0, fmt.Errorf("valor inválido")
	}
	parts := strings.Split(text, ".")
	if len(parts) > 2 {
		return 0, fmt.Errorf("valor inválido")
	}
	wholeStr := parts[0]
	fracStr := ""
	if len(parts) == 2 {
		fracStr = parts[1]
	}
	if wholeStr == "" || len(fracStr) > ECO_DECIMALS {
		return 0, fmt.Errorf("valor com mais de %d casas decimais", ECO_DECIMALS)
	}
	for _, c := range wholeStr + fracStr {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("valor inválido")
		}
	}
	whole, err := strconv.ParseUint(wholeStr, 10, 64)
	// Limite de leitura maior que o teto atual para bancos antigos
	// (teto de 350B, reserva de 10B) carregarem e migrarem; quem
	// envia continua limitado ao teto vigente nas validações de uso.
	if err != nil || whole > 400000000000 {
		return 0, fmt.Errorf("valor acima do limite permitido")
	}
	var frac uint64
	if fracStr != "" {
		frac, err = strconv.ParseUint(fracStr+strings.Repeat("0", ECO_DECIMALS-len(fracStr)), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("valor inválido")
		}
	}
	return EcoAmount(whole*ECO_SCALE + frac), nil
}

func (a *EcoAmount) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if len(text) >= 2 && text[0] == '"' {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		text = str
	}
	parsed, err := ParseEcoAmount(text)
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}

type AppState struct {
	SchemaVersion   int                `json:"schema_version"`
	AmountDecimals  int                `json:"amount_decimals"`
	Identity        NodeIdentity       `json:"identity"`
	Blockchain      []Block            `json:"blockchain"`
	Mempool         []Transaction      `json:"mempool"`
	Wallets         map[string]*Wallet `json:"wallets"`
	Emails          map[string]string  `json:"emails"`
	Tokenomics      Tokenomics         `json:"tokenomics"`
	Difficulty      uint64             `json:"difficulty"`
	LastMinedAt     int64              `json:"last_mined_at"`
	LastSolveSec    int64              `json:"last_solve_sec"`
	DifficultyTrend string             `json:"difficulty_trend"`
	// Negociações P2P registradas (preço consensual). Campo novo:
	// bancos antigos sem ele carregam normalmente (lista vazia).
	P2PTrades []P2PTrade `json:"p2p_trades,omitempty"`
}

// P2PTrade é uma negociação declarada por quem envia: quantidade de ECO
// transferida e valor total combinado em USD. Não guarda e-mail.
type P2PTrade struct {
	ID          string    `json:"id"`
	TxID        string    `json:"tx_id"`
	AmountECO   EcoAmount `json:"amount_eco"`
	TotalUSD    float64   `json:"total_usd"`
	PricePerECO float64   `json:"price_per_eco"`
	Timestamp   int64     `json:"timestamp"`
}

type Tokenomics struct {
	MaxSupply         EcoAmount `json:"max_supply"`
	TotalSupply       EcoAmount `json:"total_supply"`       // Supply emitido (Admin + Minerado - Queimado)
	CirculatingSupply EcoAmount `json:"circulating_supply"` // Exclui a reserva inicial de 10B da carteira administrativa
	MiningPool        EcoAmount `json:"mining_pool"`        // Reserva travada para mineração
	Burned            EcoAmount `json:"burned"`             // Moedas destruídas (2% por transação)
	BlockReward       EcoAmount `json:"block_reward"`
	HalvingYears      int       `json:"halving_years"`
	TxFeePercent      uint64    `json:"tx_fee_percent"`
	BurnPercent       uint64    `json:"burn_percent"`
	MintingLocked     bool      `json:"minting_locked"`
	Symbol            string    `json:"symbol"`
	Decimals          int       `json:"decimals"`
	UnitScale         uint64    `json:"unit_scale"`
}

func getEnv(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

var (
	// Chave admin: SOMENTE da variável de ambiente ADMIN_KEY (Railway).
	// Sem ela, endpoints admin ficam desativados. Nunca escrever no código:
	// a chave antiga que estava aqui deve ser considerada exposta e trocada.
	ADMIN_KEY_VAL         = getEnv("ADMIN_KEY", "")
	ADMIN_WALLET_ADDR_VAL = getEnv("ADMIN_WALLET_ADDR", ADMIN_WALLET_ADDR)
	GOOGLE_CLIENT_ID_VAL  = getEnv("GOOGLE_CLIENT_ID", GOOGLE_CLIENT_ID)
	// E-mails master (dono da carteira admin): SOMENTE de variável de
	// ambiente (MASTER_EMAILS, separados por vírgula, ou os nomes
	// antigos MASTER_EMAIL_MAIN/MASTER_EMAIL_ALT). Sem variável,
	// nenhum e-mail é master: quem já tem e-mail vinculado no banco
	// continua entrando na mesma carteira pelo vínculo gravado, e o
	// login pelas 12 palavras não depende disso.
	MASTER_EMAILS_VAL = getEnv("MASTER_EMAILS", "")
)

// masterEmails lê os e-mails master do ambiente (nunca do código).
func masterEmails() []string {
	raw := MASTER_EMAILS_VAL
	if raw == "" {
		raw = getEnv("MASTER_EMAILS", "")
	}
	parts := []string{raw, getEnv("MASTER_EMAIL_MAIN", ""), getEnv("MASTER_EMAIL_ALT", "")}
	seen := map[string]bool{}
	out := []string{}
	for _, part := range parts {
		for _, e := range strings.Split(part, ",") {
			e = strings.ToLower(strings.TrimSpace(e))
			if e != "" && strings.Contains(e, "@") && !seen[e] {
				seen[e] = true
				out = append(out, e)
			}
		}
	}
	return out
}

func isMasterEmail(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	for _, e := range masterEmails() {
		if e == email {
			return true
		}
	}
	return false
}

type Wallet struct {
	Address      string    `json:"address"`
	Balance      EcoAmount `json:"balance"`
	Pending      EcoAmount `json:"pending"`
	Email        string    `json:"-"`
	Name         string    `json:"name"`
	SessionToken string    `json:"-"`
	TokenExpiry  int64     `json:"-"`
	PublicKey    string    `json:"public_key,omitempty"`
	// Perfil: foto pequena (data URI) escolhida pelo usuário.
	Photo string `json:"photo,omitempty"`
	// Chave de recuperação de 12 palavras: SOMENTE salt + hash forte.
	// As palavras em claro nunca são guardadas nem vão para log/backup.
	RecoverySalt string `json:"recovery_salt,omitempty"`
	RecoveryHash string `json:"recovery_hash,omitempty"`
	// Índice da frase: hash forte (domínio próprio) das 12 palavras
	// normalizadas, só para ACHAR a carteira no login só com as
	// palavras, sem pedir endereço. As palavras têm ~99 bits de
	// entropia (305^12); o índice não revela as palavras e a
	// conferência final continua sendo o salt+hash iterado acima.
	RecoveryIndex string `json:"recovery_index,omitempty"`
	// Tokens de aparelho do login local: SOMENTE o hash SHA-256 do
	// token, com validade. O token em claro só existe cifrado no
	// aparelho (cofre com a senha local) e na memória da página
	// destravada. Revogar = apagar daqui; backup só leva o hash.
	DeviceTokens []DeviceToken `json:"device_tokens,omitempty"`
}

// DeviceToken é a credencial revogável/expirável de UM aparelho com
// login local cadastrado. Guardamos só o hash, nunca o token.
type DeviceToken struct {
	ID      string `json:"id"`
	Hash    string `json:"hash"`
	Created int64  `json:"created"`
	Expiry  int64  `json:"expiry"`
}

type Transaction struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Amount    EcoAmount `json:"amount"`
	Fee       EcoAmount `json:"fee"`
	Timestamp int64     `json:"timestamp"`
	// Preenchidos só em negociação P2P com valor declarado.
	IsP2P       bool    `json:"is_p2p,omitempty"`
	P2PTotalUSD float64 `json:"p2p_total_usd,omitempty"`
	PricePerECO float64 `json:"price_per_eco,omitempty"`
}

type Block struct {
	Index     int   `json:"index"`
	Timestamp int64 `json:"timestamp"`
	// WorkTimestamp é o horário do trabalho de mineração (o que entra
	// no hash). Timestamp é a chegada no servidor. Gravar os dois
	// permite a qualquer full node recalcular o hash e conferir a
	// prova de trabalho sozinho. Blocos antigos não têm o campo; o
	// node recupera o horário procurando para trás.
	WorkTimestamp int64         `json:"work_timestamp,omitempty"`
	Transactions  []Transaction `json:"transactions"`
	PrevHash      string        `json:"prev_hash"`
	Hash          string        `json:"hash"`
	Nonce         uint64        `json:"nonce"`
	Miner         string        `json:"miner"`
	Difficulty    uint64        `json:"difficulty"`
	Reward        EcoAmount     `json:"reward"`
	// Signature: assinatura Ed25519 do servidor central em bloco de
	// transferência (NETWORK_TX), para o full node recusar bloco de
	// transferência falso vindo de par. Blocos antigos não têm.
	Signature string `json:"signature,omitempty"`
}

type NodeIdentity struct {
	NodeID     string `json:"node_id"`
	PublicKey  string `json:"public_key"`
	PrivateKey []byte `json:"-"`
}

type MinerActivity struct {
	LastSeen time.Time
	Hashrate uint64
}

var (
	state        AppState
	stateMu      sync.Mutex
	activeMiners = make(map[string]MinerActivity)
)

type rateLimiter struct {
	mu      sync.Mutex
	clients map[string][]int64
}

var limiter = &rateLimiter{
	clients: make(map[string][]int64),
}

func (rl *rateLimiter) allow(ip string, maxRequests int, windowSec int64) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now().Unix()
	windowStart := now - windowSec

	valid := make([]int64, 0)
	for _, ts := range rl.clients[ip] {
		if ts > windowStart {
			valid = append(valid, ts)
		}
	}

	if len(valid) >= maxRequests {
		rl.clients[ip] = valid
		return false
	}

	valid = append(valid, now)
	rl.clients[ip] = valid
	return true
}

// getClientIP devolve o IP para rate limit/bloqueio. Na Railway, a
// borda sobrescreve X-Real-IP com o IP real de quem chamou (cópia
// enviada pelo cliente é substituída), então é esse o header
// confiável. X-Forwarded-For é IGNORADO: a primeira entrada pode ser
// declarada pelo cliente e furaria o limite trocando o valor.
// Fora da Railway (sem variáveis RAILWAY_* e sem opt-in), header
// nenhum é confiável e vale o endereço da conexão.
func getClientIP(r *http.Request) string {
	if trustXRealIP() {
		if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); ip != nil {
			return ip.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func trustXRealIP() bool {
	if getEnv("ECOPACTO_TRUST_X_REAL_IP", "") == "1" {
		return true
	}
	for _, k := range []string{"RAILWAY_ENVIRONMENT", "RAILWAY_ENVIRONMENT_NAME", "RAILWAY_SERVICE_ID", "RAILWAY_PROJECT_ID"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// rateLimitOK aplica limite por IP+rota; devolve false se estourou.
func rateLimitOK(r *http.Request, route string, maxRequests int, windowSec int64) bool {
	return limiter.allow(getClientIP(r)+":"+route, maxRequests, windowSec)
}

func generateSessionToken() (string, int64) {
	b := make([]byte, 32)
	expiry := time.Now().Unix() + 86400 // Expira em 24h
	if _, err := rand.Read(b); err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())))
		return hex.EncodeToString(sum[:]), expiry
	}
	return hex.EncodeToString(b), expiry
}

func calculateHash(b Block) string {
	txData, _ := json.Marshal(b.Transactions)
	record := fmt.Sprintf("%d%d%s%s%d%s", b.Index, b.Timestamp, string(txData), b.PrevHash, b.Nonce, b.Miner)
	h := sha256.New()
	h.Write([]byte(record))
	return hex.EncodeToString(h.Sum(nil))
}

// ---- Assinatura de bloco de transferência (NETWORK_TX) ----
// Nesta fase saldos/transferências são coordenados pelo servidor
// central; para o full node não aceitar bloco de transferência falso
// de um par, o servidor assina cada bloco NETWORK_TX com Ed25519. A
// chave privada deriva SOMENTE de variável de ambiente da Railway
// (ECOPACTO_TX_SIGNING_KEY, ou a ADMIN_KEY já existente se a
// dedicada não estiver criada): nunca fica no código, no banco, em
// log ou no chat. O node guarda só a chave PÚBLICA, buscada do
// semente por HTTPS e gravada na cópia local dele.
func txSigningKey() (ed25519.PrivateKey, bool) {
	secret := getEnv("ECOPACTO_TX_SIGNING_KEY", "")
	if secret == "" {
		secret = ADMIN_KEY_VAL
	}
	if secret == "" {
		secret = getEnv("ADMIN_KEY", "")
	}
	if strings.TrimSpace(secret) == "" {
		return nil, false
	}
	seed := sha256.Sum256([]byte("ecopacto-tx-signing-v1\x00" + secret))
	return ed25519.NewKeyFromSeed(seed[:]), true
}

func txBlockSigningPayload(b Block) []byte {
	txData, _ := json.Marshal(b.Transactions)
	return []byte(fmt.Sprintf("ecopacto-tx-block-v1|%d|%d|%s|%s|%s",
		b.Index, b.Timestamp, b.PrevHash, b.Hash, string(txData)))
}

func signTxBlock(b *Block) bool {
	priv, ok := txSigningKey()
	if !ok {
		return false
	}
	b.Signature = hex.EncodeToString(ed25519.Sign(priv, txBlockSigningPayload(*b)))
	return true
}

func txSigningPublicKeyHex() string {
	priv, ok := txSigningKey()
	if !ok {
		return ""
	}
	return hex.EncodeToString(priv.Public().(ed25519.PublicKey))
}

// Hash canônico de Prova de Trabalho (PoW) validado por servidor e minerador
func calculateWorkHash(index int, prevHash, miner string, timestamp int64, nonce uint64) (string, uint64) {
	record := fmt.Sprintf("%d:%s:%s:%d:%d", index, prevHash, miner, timestamp, nonce)
	sum := sha256.Sum256([]byte(record))
	prefix := binary.BigEndian.Uint64(sum[:8])
	return hex.EncodeToString(sum[:]), prefix
}

// Alvo de 64 bits derivado da dificuldade atual
func targetForDifficulty(difficulty uint64) uint64 {
	if difficulty < MIN_DIFFICULTY {
		difficulty = MIN_DIFFICULTY
	}
	// Com o bloco de 10 minutos, a dificuldade atual (~5 milhões)
	// precisa valer ~500 mil hashes esperados para a resolução levar
	// perto de 1 minuto num PC comum. Antes era difficulty/1000
	// (bloco de 1 minuto); agora é difficulty/10.
	expectedHashes := difficulty / 10
	if expectedHashes < 100 {
		expectedHashes = 100
	}
	return math.MaxUint64 / expectedHashes
}

// Recompensa atual com redução (halving) a cada 3 anos. Com 5 casas
// decimais a metade é exata: 50 -> 25 -> 12.50000 -> 6.25000 -> 0
// (emissão por mineração termina no ano 12).
func getCurrentBlockReward() EcoAmount {
	if state.Tokenomics.MiningPool == 0 {
		return 0
	}
	var genesisTs int64
	if len(state.Blockchain) > 0 && state.Blockchain[0].Timestamp > 0 {
		genesisTs = state.Blockchain[0].Timestamp
	} else {
		genesisTs = time.Now().Unix()
	}
	elapsed := time.Now().Unix() - genesisTs
	if elapsed < 0 {
		elapsed = 0
	}
	halvings := uint(elapsed / HALVING_INTERVAL)
	if halvings >= 4 {
		return 0
	}
	reward := INITIAL_BLOCK_REWARD >> halvings
	return reward
}

// Recalcula métricas de supply de forma consistente e travada ao teto de 30B
func syncTokenomicsTotalsLocked() {
	var totalBalances EcoAmount
	for _, w := range state.Wallets {
		if w == nil {
			continue
		}
		totalBalances += w.Balance
	}

	used := totalBalances + state.Tokenomics.Burned
	if MAX_SUPPLY > used {
		state.Tokenomics.MiningPool = MAX_SUPPLY - used
	} else {
		state.Tokenomics.MiningPool = 0
	}

	// Sem reserva administrativa: tudo que existe foi minerado.
	// Supply Total = Supply Circulante = soma dos saldos.
	state.Tokenomics.MaxSupply = MAX_SUPPLY
	state.Tokenomics.TotalSupply = totalBalances
	state.Tokenomics.CirculatingSupply = totalBalances

	state.Tokenomics.BlockReward = getCurrentBlockReward()
	state.Tokenomics.HalvingYears = 3
	state.Tokenomics.TxFeePercent = TX_FEE_PERCENT
	state.Tokenomics.BurnPercent = BURN_PERCENT
	state.Tokenomics.MintingLocked = true
	state.Tokenomics.Symbol = "ECO"
	state.Tokenomics.Decimals = ECO_DECIMALS
	state.Tokenomics.UnitScale = ECO_SCALE
}

func getNetworkDifficultyLocked() uint64 {
	if state.Difficulty < MIN_DIFFICULTY {
		return BASE_DIFFICULTY
	}
	return state.Difficulty
}

func secondsUntilNextBlockLocked(nowUnix int64) int64 {
	if state.LastMinedAt <= 0 {
		return 0
	}
	nextAllowed := state.LastMinedAt + MIN_BLOCK_WAIT_SEC
	if nowUnix >= nextAllowed {
		return 0
	}
	return nextAllowed - nowUnix
}

// Ajuste dinâmico de dificuldade a cada bloco, proporcional ao tempo
// de resolução: resolveu rápido demais, sobe; lento demais, desce.
// O passo é limitado a no máximo 4x para cima e 1/4 para baixo por
// bloco, para a rede não travar por horas com poucos mineradores nem
// disparar blocos em sequência quando entra muita gente.
func adjustDifficultyLocked(nowUnix int64) {
	if state.Difficulty < MIN_DIFFICULTY {
		state.Difficulty = BASE_DIFFICULTY
	}
	// Primeiro bloco minerado ainda não tinha janela anterior
	if state.LastMinedAt <= 0 {
		state.LastSolveSec = TARGET_SOLVE_SEC
		state.DifficultyTrend = "STABLE"
		return
	}

	workOpenedAt := state.LastMinedAt + MIN_BLOCK_WAIT_SEC
	solveSec := nowUnix - workOpenedAt
	if solveSec < 1 {
		solveSec = 1
	}
	state.LastSolveSec = solveSec

	oldDiff := state.Difficulty
	// Novo alvo proporcional: dificuldade * (alvo / tempo real),
	// limitado entre 1/4 e 4x do valor atual por bloco.
	scaled := float64(oldDiff) * float64(TARGET_SOLVE_SEC) / float64(solveSec)
	minStep := float64(oldDiff) / 4
	maxStep := float64(oldDiff) * 4
	if scaled < minStep {
		scaled = minStep
	}
	if scaled > maxStep {
		scaled = maxStep
	}
	newDiff := uint64(scaled)
	if newDiff < MIN_DIFFICULTY {
		newDiff = MIN_DIFFICULTY
	}
	if newDiff > MAX_DIFFICULTY {
		newDiff = MAX_DIFFICULTY
	}

	switch {
	case solveSec < FAST_SOLVE_THRESHOLD:
		state.DifficultyTrend = "UP"
	case solveSec > SLOW_SOLVE_THRESHOLD:
		state.DifficultyTrend = "DOWN"
	default:
		state.DifficultyTrend = "STABLE"
	}
	state.Difficulty = newDiff
}

// ---- PREÇO CONSENSUAL P2P ----
// Não existe preço oficial nem referência inventada: o preço de mercado é a
// MEDIANA do preço por ECO das últimas P2P_PRICE_WINDOW_TRADES negociações
// registradas. A mediana (e não a média) faz uma negociação isolada fora da
// curva pesar pouco. Com menos de P2P_MIN_TRADES_FOR_REFERENCE negociações o
// preço é apenas indicativo ("formando preço") e as travas de 3x ainda não
// valem: as primeiras negociações são livres para o consenso nascer.

func medianFloat(values []float64) (float64, bool) {
	if len(values) == 0 {
		return 0, false
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid], true
	}
	return (sorted[mid-1] + sorted[mid]) / 2, true
}

// Preço mediano das últimas negociações (janela por quantidade, não por
// tempo: numa rede pequena, janela de tempo deixaria o preço sumir).
func p2pMedianPriceLocked(trades []P2PTrade) (float64, bool) {
	if len(trades) > P2P_PRICE_WINDOW_TRADES {
		trades = trades[len(trades)-P2P_PRICE_WINDOW_TRADES:]
	}
	prices := make([]float64, 0, len(trades))
	for _, tr := range trades {
		if tr.PricePerECO > 0 && !math.IsNaN(tr.PricePerECO) && !math.IsInf(tr.PricePerECO, 0) {
			prices = append(prices, tr.PricePerECO)
		}
	}
	return medianFloat(prices)
}

// Referência formada = já há negociações suficientes para as travas de 3x.
func p2pReferenceLocked() (price float64, trades int, formed bool) {
	price, ok := p2pMedianPriceLocked(state.P2PTrades)
	trades = len(state.P2PTrades)
	if !ok {
		return 0, trades, false
	}
	return price, trades, trades >= P2P_MIN_TRADES_FOR_REFERENCE
}

// Valida uma negociação P2P declarada. Retorna preço por ECO ou erro claro.
func validateP2PTradeLocked(amountECO EcoAmount, totalUSD float64) (float64, string) {
	if amountECO == 0 {
		return 0, "Quantidade de ECO inválida para negociação P2P"
	}
	if math.IsNaN(totalUSD) || math.IsInf(totalUSD, 0) || totalUSD <= 0 {
		return 0, "Valor em USD inválido para negociação P2P"
	}
	if totalUSD > P2P_MAX_TOTAL_USD {
		return 0, "Valor em USD acima do limite permitido"
	}
	pricePerECO := totalUSD / amountECO.EcoFloat()
	if pricePerECO <= 0 || math.IsNaN(pricePerECO) || math.IsInf(pricePerECO, 0) {
		return 0, "Preço por ECO inválido"
	}
	// Travas anti-manipulação NO SERVIDOR, só depois que o consenso forma
	// uma referência. Antes disso, as primeiras negociações são livres.
	if ref, _, formed := p2pReferenceLocked(); formed && ref > 0 {
		if pricePerECO > ref*3 {
			return 0, fmt.Sprintf("Negociação rejeitada por segurança: preço por ECO ($%.6f) acima de 3x o preço de referência formado pelas negociações P2P ($%.6f).", pricePerECO, ref)
		}
		if pricePerECO < ref/3 {
			return 0, fmt.Sprintf("Negociação rejeitada por segurança: preço por ECO ($%.6f) abaixo de 1/3 do preço de referência formado pelas negociações P2P ($%.6f).", pricePerECO, ref)
		}
	}
	return pricePerECO, ""
}

func recordP2PTradeLocked(txID string, amountECO EcoAmount, totalUSD, pricePerECO float64, nowUnix int64) P2PTrade {
	trade := P2PTrade{
		ID:          "P2P_" + strings.TrimPrefix(txID, "TX_"),
		TxID:        txID,
		AmountECO:   amountECO,
		TotalUSD:    totalUSD,
		PricePerECO: pricePerECO,
		Timestamp:   nowUnix,
	}
	state.P2PTrades = append(state.P2PTrades, trade)
	if len(state.P2PTrades) > P2P_MAX_STORED_TRADES {
		state.P2PTrades = append([]P2PTrade(nil), state.P2PTrades[len(state.P2PTrades)-P2P_MAX_STORED_TRADES:]...)
	}
	return trade
}

// Estatísticas de mercado para /network. Sem negociações: preço 0 (a tela
// mostra "ainda sem negociações", sem fingir valor).
func p2pMarketStatsLocked(nowUnix int64) map[string]interface{} {
	price, trades, formed := p2pReferenceLocked()

	var volume24hUSD float64
	var volume24hECO EcoAmount
	var tradesBefore24h []P2PTrade
	for _, tr := range state.P2PTrades {
		if nowUnix-tr.Timestamp <= 86400 && tr.Timestamp <= nowUnix {
			volume24hUSD += tr.TotalUSD
			volume24hECO += tr.AmountECO
		}
		if tr.Timestamp <= nowUnix-86400 {
			tradesBefore24h = append(tradesBefore24h, tr)
		}
	}

	// Variação 24h: preço atual x mediana das negociações de até 24h atrás.
	// Sem base de comparação, fica null (a tela mostra "—").
	var change24h interface{}
	if price > 0 {
		if prev, ok := p2pMedianPriceLocked(tradesBefore24h); ok && prev > 0 {
			change24h = (price - prev) / prev * 100
		}
	}

	recent := make([]map[string]interface{}, 0, 10)
	for i := len(state.P2PTrades) - 1; i >= 0 && len(recent) < 10; i-- {
		tr := state.P2PTrades[i]
		recent = append(recent, map[string]interface{}{
			"id":            tr.ID,
			"tx_id":         tr.TxID,
			"amount_eco":    tr.AmountECO,
			"total_usd":     tr.TotalUSD,
			"price_per_eco": tr.PricePerECO,
			"timestamp":     tr.Timestamp,
		})
	}

	return map[string]interface{}{
		"price_usd":                price,
		"price_change_24h_percent": change24h,
		"volume_24h_usd":           volume24hUSD,
		"volume_24h_eco":           volume24hECO,
		"market_cap_usd":           price * state.Tokenomics.CirculatingSupply.EcoFloat(),
		"p2p_trades_count":         trades,
		"p2p_reference_formed":     formed,
		"p2p_min_trades_reference": P2P_MIN_TRADES_FOR_REFERENCE,
		"recent_p2p_trades":        recent,
	}
}

func getNetworkStatsLocked() map[string]interface{} {
	syncTokenomicsTotalsLocked()

	latestBlock := 0
	lastBlockHash := "0"
	var genesisTs int64 = time.Now().Unix()
	if len(state.Blockchain) > 0 {
		genesisTs = state.Blockchain[0].Timestamp
		last := state.Blockchain[len(state.Blockchain)-1]
		latestBlock = last.Index
		lastBlockHash = last.Hash
	}

	nowUnix := time.Now().Unix()
	nextHalvingTs := genesisTs + HALVING_INTERVAL
	for nextHalvingTs <= nowUnix {
		nextHalvingTs += HALVING_INTERVAL
	}

	var totalTx int
	var txToday int
	var totalPending EcoAmount
	for _, w := range state.Wallets {
		if w != nil {
			totalPending += w.Pending
		}
	}
	for _, b := range state.Blockchain {
		totalTx += len(b.Transactions)
		if nowUnix-b.Timestamp <= 86400 {
			txToday += len(b.Transactions)
		}
	}

	var totalHashrate uint64
	activeMinerCount := 0
	cutoff := time.Now().Add(-2 * time.Minute)
	for addr, m := range activeMiners {
		if m.LastSeen.Before(cutoff) {
			delete(activeMiners, addr)
			continue
		}
		activeMinerCount++
		totalHashrate += m.Hashrate
	}

	trend := state.DifficultyTrend
	if trend == "" {
		trend = "STABLE"
	}

	stats := map[string]interface{}{
		"status":                   "ONLINE",
		"node_name":                "ecopacto-api-production.up.railway.app",
		"node_id":                  state.Identity.NodeID,
		"block_height":             len(state.Blockchain),
		"latest_block":             latestBlock,
		"latest_block_hash":        lastBlockHash,
		"difficulty":               getNetworkDifficultyLocked(),
		"difficulty_trend":         trend,
		"last_solve_seconds":       state.LastSolveSec,
		"seconds_until_next_block": secondsUntilNextBlockLocked(nowUnix),
		"network_hashrate_hs":      totalHashrate,
		"active_miners":            activeMinerCount,
		"active_wallets":           len(state.Wallets),
		"active_nodes":             activeNodeCount(),
		"tx_today":                 txToday,
		"total_tx":                 totalTx,
		"block_interval_seconds":   BLOCK_INTERVAL_SEC,
		"next_halving_timestamp":   nextHalvingTs,
		"next_halving_date":        time.Unix(nextHalvingTs, 0).UTC().Format("02/01/2006"),
		"max_supply":               MAX_SUPPLY,
		"total_supply":             state.Tokenomics.TotalSupply,
		"circulating_supply":       state.Tokenomics.CirculatingSupply,
		"pending_mining":           totalPending,
		"mining_pool":              state.Tokenomics.MiningPool,
		"burned":                   state.Tokenomics.Burned,
		"block_reward":             state.Tokenomics.BlockReward,
		"halving_years":            3,
		"tx_fee_percent":           TX_FEE_PERCENT,
		"burn_percent":             BURN_PERCENT,
		"minting_locked":           true,
		"symbol":                   "ECO",
		"decimals":                 ECO_DECIMALS,
		"unit_scale":               ECO_SCALE,
		"max_supply_units":         strconv.FormatUint(MAX_SUPPLY.Units(), 10),
		"circulating_supply_units": strconv.FormatUint(state.Tokenomics.CirculatingSupply.Units(), 10),
		"block_reward_units":       strconv.FormatUint(state.Tokenomics.BlockReward.Units(), 10),
	}
	for k, v := range p2pMarketStatsLocked(nowUnix) {
		stats[k] = v
	}
	return stats
}

// SISTEMA DE PAGAMENTO LEGADO (mantido para limpar eventuais saldos pendentes antigos)
func midnightPayoutTask() {
	for {
		now := time.Now()
		nextMidnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
		time.Sleep(time.Until(nextMidnight))

		stateMu.Lock()
		changed := false
		for _, w := range state.Wallets {
			if w == nil || w.Pending == 0 {
				continue
			}
			payout := w.Pending
			if state.Tokenomics.MiningPool < payout {
				payout = state.Tokenomics.MiningPool
			}
			if payout > 0 {
				w.Balance += payout
				changed = true
			}
			w.Pending = 0
		}
		if changed {
			syncTokenomicsTotalsLocked()
			saveState()
		}
		stateMu.Unlock()
	}
}

// ENVIO COM TAXA DE 2%, QUEIMA INTEGRAL DE 2% E VERIFICAÇÃO DE SESSÃO COM EXPIRAÇÃO DE 24H
func sendHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)

	clientIP := getClientIP(r)
	if !limiter.allow(clientIP, 20, 60) {
		http.Error(w, "Muitas requisições. Tente novamente em instantes.", http.StatusTooManyRequests)
		return
	}

	var req struct {
		From         string    `json:"from"`
		To           string    `json:"to"`
		Amount       EcoAmount `json:"amount"`
		SessionToken string    `json:"session_token"`
		IsP2P        bool      `json:"is_p2p"`
		P2PUSD       float64   `json:"p2p_usd"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}

	req.From = strings.TrimSpace(req.From)
	req.To = strings.TrimSpace(req.To)
	token := strings.TrimSpace(req.SessionToken)
	if token == "" {
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
			token = strings.TrimSpace(authHdr[7:])
		}
	}

	if req.Amount == 0 || req.From == "" || req.To == "" {
		http.Error(w, "Dados da transação inválidos", http.StatusBadRequest)
		return
	}
	if req.From == req.To {
		http.Error(w, "Origem e destino não podem ser iguais", http.StatusBadRequest)
		return
	}

	if _, ok := txSigningKey(); !ok {
		// Sem chave de assinatura no ambiente, não cria bloco de
		// transferência que o full node recusaria depois.
		http.Error(w, "Transferência temporariamente indisponível. Tente de novo em instantes.", http.StatusServiceUnavailable)
		return
	}

	stateMu.Lock()
	defer stateMu.Unlock()

	from := state.Wallets[req.From]
	to, destExists := state.Wallets[req.To]
	if from == nil {
		http.Error(w, "Carteira de origem não encontrada", http.StatusNotFound)
		return
	}
	if authWalletLocked(req.From, token) == nil {
		http.Error(w, "Sessão expirada ou inválida. Faça login novamente.", http.StatusUnauthorized)
		return
	}
	if !destExists || to == nil {
		http.Error(w, "Carteira de destino não encontrada", http.StatusNotFound)
		return
	}

	// Evita overflow e garante taxa de 2% -> 2% queimado
	if req.Amount > MAX_SUPPLY {
		http.Error(w, "Valor excede o limite permitido", http.StatusBadRequest)
		return
	}
	// Taxa de 2% em unidades mínimas, arredondada para baixo (floor):
	// o resto fica com quem envia. Débito = valor + taxa, crédito = valor,
	// queima = taxa: nenhuma unidade é criada nem some.
	fee := EcoAmount((req.Amount.Units() * TX_FEE_PERCENT) / 100)
	if req.Amount > from.Balance || fee > from.Balance-req.Amount {
		http.Error(w, "Saldo insuficiente (inclui taxa de 2%)", http.StatusBadRequest)
		return
	}

	// Negociação P2P: valida valor e travas de 3x no servidor ANTES de
	// mexer em qualquer saldo. Transferência simples ignora p2p_usd.
	var p2pPricePerECO float64
	if req.IsP2P {
		price, errMsg := validateP2PTradeLocked(req.Amount, req.P2PUSD)
		if errMsg != "" {
			http.Error(w, errMsg, http.StatusBadRequest)
			return
		}
		p2pPricePerECO = price
	}

	burn := fee
	from.Balance -= (req.Amount + fee)
	to.Balance += req.Amount
	state.Tokenomics.Burned += burn
	syncTokenomicsTotalsLocked()

	nowUnix := time.Now().Unix()
	txSum := sha256.Sum256([]byte(fmt.Sprintf("%s->%s:%d:%d", req.From, req.To, req.Amount, time.Now().UnixNano())))
	txID := "TX_" + hex.EncodeToString(txSum[:])[:16]
	tx := Transaction{
		ID:        txID,
		From:      req.From,
		To:        req.To,
		Amount:    req.Amount,
		Fee:       fee,
		Timestamp: nowUnix,
	}
	var recordedTrade *P2PTrade
	if req.IsP2P {
		tx.IsP2P = true
		tx.P2PTotalUSD = req.P2PUSD
		tx.PricePerECO = p2pPricePerECO
		trade := recordP2PTradeLocked(txID, req.Amount, req.P2PUSD, p2pPricePerECO, nowUnix)
		recordedTrade = &trade
	}
	prevHash := "0"
	if len(state.Blockchain) > 0 {
		prevHash = state.Blockchain[len(state.Blockchain)-1].Hash
	}
	newBlock := Block{
		Index:        len(state.Blockchain),
		Timestamp:    nowUnix,
		Transactions: []Transaction{tx},
		PrevHash:     prevHash,
		Nonce:        0,
		Miner:        "NETWORK_TX",
		Difficulty:   getNetworkDifficultyLocked(),
		Reward:       0,
	}
	newBlock.Hash = calculateHash(newBlock)
	if !signTxBlock(&newBlock) {
		http.Error(w, "Transferência temporariamente indisponível. Tente de novo em instantes.", http.StatusServiceUnavailable)
		return
	}
	state.Blockchain = append(state.Blockchain, newBlock)

	saveState()
	w.Header().Set("Content-Type", "application/json")
	resp := map[string]interface{}{
		"status":            "Transação Concluída",
		"tx_id":             txID,
		"block_index":       newBlock.Index,
		"amount":            req.Amount,
		"new_balance":       from.Balance,
		"new_balance_units": strconv.FormatUint(from.Balance.Units(), 10),
		"taxa":              fee,
		"queimado":          burn,
		"decimals":          ECO_DECIMALS,
	}
	if recordedTrade != nil {
		market := p2pMarketStatsLocked(nowUnix)
		resp["is_p2p"] = true
		resp["p2p_trade"] = recordedTrade
		resp["price_per_eco"] = recordedTrade.PricePerECO
		resp["price_usd"] = market["price_usd"]
		resp["p2p_trades_count"] = market["p2p_trades_count"]
		resp["p2p_reference_formed"] = market["p2p_reference_formed"]
	}
	json.NewEncoder(w).Encode(resp)
}

var verifyGoogleCredentialFn = verifyGoogleCredential

func verifyGoogleCredential(idToken string) (email string, name string, ok bool) {
	if strings.TrimSpace(idToken) == "" {
		return "", "", false
	}
	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Get("https://oauth2.googleapis.com/tokeninfo?id_token=" + url.QueryEscape(idToken))
	if err != nil {
		return "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", false
	}
	var info struct {
		Aud           string      `json:"aud"`
		Email         string      `json:"email"`
		EmailVerified interface{} `json:"email_verified"`
		Name          string      `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", "", false
	}

	targetAud := GOOGLE_CLIENT_ID
	if val := getEnv("GOOGLE_CLIENT_ID", ""); val != "" {
		targetAud = val
	}
	if info.Aud != targetAud && info.Aud != GOOGLE_CLIENT_ID {
		return "", "", false
	}

	verified := false
	switch v := info.EmailVerified.(type) {
	case bool:
		verified = v
	case string:
		verified = strings.EqualFold(v, "true")
	}

	if !verified || strings.TrimSpace(info.Email) == "" {
		return "", "", false
	}

	return strings.ToLower(strings.TrimSpace(info.Email)), strings.TrimSpace(info.Name), true
}

func loginHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)

	var req struct {
		Email      string `json:"email"`
		Name       string `json:"name"`
		Credential string `json:"credential"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))
	name := strings.TrimSpace(req.Name)
	// Login SOMENTE com Google verificado no servidor. Sem credential
	// válido: 401 para qualquer e-mail, sem criar carteira nem sessão.
	// Não existe atalho por e-mail nem por chave admin no corpo.
	if strings.TrimSpace(req.Credential) == "" {
		http.Error(w, "Entre com sua conta Google para acessar a carteira.", http.StatusUnauthorized)
		return
	}
	gEmail, gName, ok := verifyGoogleCredentialFn(req.Credential)
	if !ok {
		http.Error(w, "Token Google inválido ou expirado", http.StatusUnauthorized)
		return
	}
	email = gEmail
	if gName != "" {
		name = gName
	}

	if email == "" || !strings.Contains(email, "@") {
		http.Error(w, "E-mail inválido", http.StatusBadRequest)
		return
	}

	isMaster := isMasterEmail(email)

	stateMu.Lock()
	defer stateMu.Unlock()

	if isMaster {
		state.Emails[email] = ADMIN_WALLET_ADDR
		adminW := state.Wallets[ADMIN_WALLET_ADDR]
		if adminW == nil {
			adminW = &Wallet{
				Address: ADMIN_WALLET_ADDR,
				Balance: 0, // sem reserva: saldo só do que minerar
				Email:   email,
				Name:    "Carteira EcoPacto",
			}
			state.Wallets[ADMIN_WALLET_ADDR] = adminW
		}
		tok, exp := generateSessionToken()
		adminW.SessionToken = tok
		adminW.TokenExpiry = exp
		syncTokenomicsTotalsLocked()
		saveState()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"address":       adminW.Address,
			"balance":       adminW.Balance,
			"balance_units": strconv.FormatUint(adminW.Balance.Units(), 10),
			"pending":       adminW.Pending,
			"decimals":      ECO_DECIMALS,
			"name":          adminW.Name,
			"photo":         adminW.Photo,
			"has_recovery":  adminW.RecoveryHash != "",
			"email":         email,
			"session_token": adminW.SessionToken,
			"token_expiry":  adminW.TokenExpiry,
		})
		return
	}

	if addr, exists := state.Emails[email]; exists {
		if wallet, ok := state.Wallets[addr]; ok && wallet != nil {
			tok, exp := generateSessionToken()
			wallet.SessionToken = tok
			wallet.TokenExpiry = exp
			saveState()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"address":       wallet.Address,
				"balance":       wallet.Balance,
				"balance_units": strconv.FormatUint(wallet.Balance.Units(), 10),
				"pending":       wallet.Pending,
				"decimals":      ECO_DECIMALS,
				"name":          wallet.Name,
				"photo":         wallet.Photo,
				"has_recovery":  wallet.RecoveryHash != "",
				"email":         email,
				"session_token": wallet.SessionToken,
				"token_expiry":  wallet.TokenExpiry,
			})
			return
		}
	}

	hash := sha256.Sum256([]byte(email + time.Now().String()))
	address := "ECO_" + hex.EncodeToString(hash[:])[:24]
	if name == "" {
		name = "Usuário ECO"
	}
	sessTok, sessExp := generateSessionToken()
	newWallet := &Wallet{
		Address:      address,
		Balance:      0,
		Email:        email,
		Name:         name,
		SessionToken: sessTok,
		TokenExpiry:  sessExp,
	}
	state.Wallets[address] = newWallet
	state.Emails[email] = address
	saveState()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"address":       newWallet.Address,
		"balance":       newWallet.Balance,
		"pending":       newWallet.Pending,
		"name":          newWallet.Name,
		"photo":         newWallet.Photo,
		"has_recovery":  false,
		"is_new_wallet": true,
		"email":         email,
		"session_token": sessTok,
		"token_expiry":  sessExp,
	})
}

// ---- PERSISTÊNCIA (moedas não somem em atualização) ----
// O banco é um arquivo JSON. Em produção ele DEVE ficar num volume
// persistente da Railway: monte o volume em /data e defina
// ECOPACTO_DB_PATH=/data/blockchain.db (ou DATA_DIR=/data). Sem isso,
// cada redeploy pode começar com disco vazio e os saldos somem.
// Padrão sem variável: "blockchain.db" ao lado do executável (como antes).

var (
	dbPathOverride string // só para testes
	backupKeep     = 20   // backups datados mantidos em backups/
	backupInterval = time.Hour
	lastBackupAt   time.Time
	backupMu       sync.Mutex
)

func dbPath() string {
	if dbPathOverride != "" {
		return dbPathOverride
	}
	if path := strings.TrimSpace(os.Getenv("ECOPACTO_DB_PATH")); path != "" {
		return path
	}
	if dir := strings.TrimSpace(os.Getenv("DATA_DIR")); dir != "" {
		return filepath.Join(dir, DB_FILE)
	}
	return DB_FILE
}

func backupDir() string {
	return filepath.Join(filepath.Dir(dbPath()), "backups")
}

// Grava cópia datada em backups/ e mantém só as últimas backupKeep.
// Falha de backup nunca trava o servidor: só registra no log.
func writeBackup(data []byte, force bool) string {
	backupMu.Lock()
	defer backupMu.Unlock()
	if !force && time.Since(lastBackupAt) < backupInterval {
		return ""
	}
	dir := backupDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		fmt.Println("Backup: não consegui criar pasta:", err)
		return ""
	}
	name := "blockchain-" + time.Now().UTC().Format("20060102-150405.000000000") + ".db"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		fmt.Println("Backup: não consegui gravar:", err)
		return ""
	}
	lastBackupAt = time.Now()
	// Rotação: apaga os mais antigos além do limite.
	entries, err := os.ReadDir(dir)
	if err == nil {
		var backups []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "blockchain-") && strings.HasSuffix(e.Name(), ".db") {
				backups = append(backups, e.Name())
			}
		}
		sort.Strings(backups)
		for len(backups) > backupKeep {
			_ = os.Remove(filepath.Join(dir, backups[0]))
			backups = backups[1:]
		}
	}
	return path
}

func saveState() {
	state.SchemaVersion = SCHEMA_VERSION
	state.AmountDecimals = ECO_DECIMALS
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		fmt.Println("Erro ao serializar estado:", err)
		return
	}
	path := dbPath()
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			fmt.Println("Erro ao criar pasta do banco:", err)
			return
		}
	}
	// Escrita atômica: grava em arquivo temporário no mesmo disco,
	// sincroniza e renomeia por cima. Queda no meio não corrompe o banco.
	tmpFile := path + ".tmp"
	f, err := os.OpenFile(tmpFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		fmt.Println("Erro ao gravar banco:", err)
		return
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		fmt.Println("Erro ao gravar banco:", err)
		return
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		fmt.Println("Erro ao fechar banco:", err)
		return
	}
	if err := os.Rename(tmpFile, path); err != nil {
		fmt.Println("Erro ao concluir gravação do banco:", err)
		return
	}
	if dirFile, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dirFile.Sync()
		dirFile.Close()
	}
	writeBackup(data, false)
}

// Autenticação admin existente (chave em variável de ambiente ADMIN_KEY).
func isAdminRequest(r *http.Request) bool {
	key := strings.TrimSpace(r.Header.Get("X-Admin-Key"))
	if key == "" {
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			key = strings.TrimSpace(auth[7:])
		}
	}
	return ADMIN_KEY_VAL != "" && key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(ADMIN_KEY_VAL)) == 1
}

// Migração para a nova emissão (schema v3): teto de 30B, sem reserva
// administrativa. Bancos antigos (schema < 3) têm a reserva de 10B
// misturada no saldo da carteira admin; subtraímos exatamente os
// 10B da reserva, preservando tudo que foi minerado de verdade
// (ex.: saldo 10.000.000.040 vira 40). Roda uma vez só: ao final o
// schema vira 3 e a subtração nunca se repete.
func enforceTokenomicsCap() {
	changed := false
	if state.Wallets == nil {
		state.Wallets = make(map[string]*Wallet)
		changed = true
	}
	if state.Emails == nil {
		state.Emails = make(map[string]string)
		changed = true
	}

	if state.Wallets[ADMIN_WALLET_ADDR] == nil {
		state.Wallets[ADMIN_WALLET_ADDR] = &Wallet{
			Address: ADMIN_WALLET_ADDR,
			Balance: 0,
			Name:    "Carteira EcoPacto",
		}
		changed = true
	} else if state.SchemaVersion < SCHEMA_VERSION {
		admin := state.Wallets[ADMIN_WALLET_ADDR]
		if admin.Balance >= LEGACY_ADMIN_RESERVE {
			admin.Balance -= LEGACY_ADMIN_RESERVE
			changed = true
		}
		// Se o saldo admin já estiver abaixo da reserva antiga, não
		// mexemos: pode ser só o minerado, e moeda minerada não some.
	}
	if state.SchemaVersion < SCHEMA_VERSION {
		state.SchemaVersion = SCHEMA_VERSION
		changed = true
	}

	// Migra eventuais recompensas pendentes antigas direto para o saldo
	for _, w := range state.Wallets {
		if w != nil && w.Pending > 0 {
			w.Balance += w.Pending
			w.Pending = 0
			changed = true
		}
	}

	for _, e := range masterEmails() {
		if state.Emails[e] != ADMIN_WALLET_ADDR {
			state.Emails[e] = ADMIN_WALLET_ADDR
			changed = true
		}
	}

	if state.Difficulty < MIN_DIFFICULTY {
		state.Difficulty = BASE_DIFFICULTY
		changed = true
	}
	if state.DifficultyTrend == "" {
		state.DifficultyTrend = "STABLE"
		changed = true
	}

	// Recupera timestamp do último bloco minerado se existir
	if state.LastMinedAt == 0 && len(state.Blockchain) > 1 {
		for i := len(state.Blockchain) - 1; i >= 1; i-- {
			if state.Blockchain[i].Miner != "NETWORK_TX" && state.Blockchain[i].Miner != "GENESIS" {
				state.LastMinedAt = state.Blockchain[i].Timestamp
				changed = true
				break
			}
		}
	}

	syncTokenomicsTotalsLocked()
	if changed {
		saveState()
	}
}

func loadState() {
	path := dbPath()
	file, err := os.ReadFile(path)
	if err != nil && path != DB_FILE {
		// Primeira vez com volume: se ainda existe o banco antigo ao lado
		// do executável, copia para o caminho novo em vez de começar do
		// zero. (Se o disco antigo já foi apagado pelo redeploy, restaure
		// pelo endpoint admin /admin/restore com um backup baixado antes.)
		if legacy, lerr := os.ReadFile(DB_FILE); lerr == nil {
			if dir := filepath.Dir(path); dir != "." && dir != "" {
				_ = os.MkdirAll(dir, 0700)
			}
			if os.WriteFile(path, legacy, 0600) == nil {
				file, err = legacy, nil
				fmt.Println("Banco antigo copiado para o volume:", path)
			}
		}
	}
	if err == nil && json.Unmarshal(file, &state) == nil {
		// Backup do arquivo como estava antes de qualquer migração.
		writeBackup(file, true)
		enforceTokenomicsCap()
		saveState() // regrava já no formato atual (schema v2, decimais)
	} else {
		if err == nil {
			fmt.Println("Banco existente ilegível; preservando cópia e iniciando novo estado.")
			writeBackup(file, true)
		}
		initSystem()
	}
}

func initSystem() {
	pub, priv, _ := ed25519.GenerateKey(nil)
	state = AppState{
		SchemaVersion:  SCHEMA_VERSION,
		AmountDecimals: ECO_DECIMALS,
		Identity: NodeIdentity{
			NodeID:     "NODE_" + hex.EncodeToString(sha256.New().Sum([]byte(time.Now().String())))[:12],
			PublicKey:  hex.EncodeToString(pub),
			PrivateKey: priv,
		},
		Wallets:         make(map[string]*Wallet),
		Emails:          make(map[string]string),
		Difficulty:      BASE_DIFFICULTY,
		DifficultyTrend: "STABLE",
		Tokenomics: Tokenomics{
			MaxSupply:     MAX_SUPPLY,
			TotalSupply:   0,
			MiningPool:    INITIAL_MINING_POOL,
			Burned:        0,
			BlockReward:   INITIAL_BLOCK_REWARD,
			HalvingYears:  3,
			TxFeePercent:  TX_FEE_PERCENT,
			BurnPercent:   BURN_PERCENT,
			MintingLocked: true,
			Symbol:        "ECO",
		},
	}
	genesis := Block{Index: 0, Timestamp: time.Now().Unix(), PrevHash: "0", Miner: "GENESIS", Difficulty: BASE_DIFFICULTY}
	genesis.Hash = calculateHash(genesis)
	state.Blockchain = append(state.Blockchain, genesis)

	state.Wallets[ADMIN_WALLET_ADDR] = &Wallet{
		Address: ADMIN_WALLET_ADDR,
		Balance: 0, // sem reserva administrativa: nasce zerado, igual a todos
		Name:    "Carteira EcoPacto",
	}
	for _, e := range masterEmails() {
		state.Emails[e] = ADMIN_WALLET_ADDR
	}

	syncTokenomicsTotalsLocked()
	saveState()
}

// Função pura de validação e submissão de bloco minerado (facilita testes automatizados e segurança)
func processMinedBlockLocked(addr string, index int, prevHash string, timestamp int64, nonce uint64, submittedHash string, hashrate uint64, nowUnix int64) (map[string]interface{}, int, string) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, http.StatusBadRequest, "Endereço obrigatório"
	}
	wallet, ok := state.Wallets[addr]
	if !ok || wallet == nil {
		return nil, http.StatusNotFound, "Carteira não encontrada"
	}

	// 1. Verifica a espera mínima entre blocos (alvo de 10 minutos)
	if waitSec := secondsUntilNextBlockLocked(nowUnix); waitSec > 0 {
		return map[string]interface{}{
			"error":             "Aguarde o intervalo entre blocos (alvo de 10 minutos)",
			"seconds_remaining": waitSec,
		}, http.StatusTooManyRequests, fmt.Sprintf("Aguarde %ds para o próximo bloco", waitSec)
	}

	// 2. Verifica altura e encadeamento da blockchain (evita replay e blocos antigos)
	expectedIndex := len(state.Blockchain)
	expectedPrevHash := "0"
	var lastBlockTs int64
	if len(state.Blockchain) > 0 {
		last := state.Blockchain[len(state.Blockchain)-1]
		expectedPrevHash = last.Hash
		lastBlockTs = last.Timestamp
	}
	if index != expectedIndex || !strings.EqualFold(prevHash, expectedPrevHash) {
		return nil, http.StatusConflict, "Bloco desatualizado. Sincronize o trabalho atual."
	}

	// 3. Valida janela de timestamp
	if timestamp < lastBlockTs || timestamp > nowUnix+30 {
		return nil, http.StatusBadRequest, "Timestamp do bloco fora da janela permitida"
	}

	// 4. Validação real de Prova de Trabalho (SHA-256 <= target)
	diff := getNetworkDifficultyLocked()
	target := targetForDifficulty(diff)
	expectedHash, prefix := calculateWorkHash(index, expectedPrevHash, addr, timestamp, nonce)
	if !strings.EqualFold(submittedHash, expectedHash) || prefix > target {
		return nil, http.StatusBadRequest, "Prova de trabalho (PoW) inválida para a dificuldade atual"
	}

	// 5. Verifica limite de emissão (travado em 30B)
	syncTokenomicsTotalsLocked()
	reward := getCurrentBlockReward()
	if reward == 0 || state.Tokenomics.MiningPool < reward {
		return nil, http.StatusForbidden, "Produção travada: supply máximo atingido"
	}

	// 6. Bloco validado -> credita recompensa imediatamente & ajusta dificuldade
	if hashrate == 0 {
		hashrate = 125
	}
	if hashrate > 1_000_000_000_000 {
		hashrate = 1_000_000_000_000
	}
	activeMiners[addr] = MinerActivity{LastSeen: time.Now(), Hashrate: hashrate}

	oldDiff := diff
	adjustDifficultyLocked(nowUnix)
	state.LastMinedAt = nowUnix

	newBlock := Block{
		Index:         expectedIndex,
		Timestamp:     nowUnix,
		WorkTimestamp: timestamp,
		Transactions:  []Transaction{},
		PrevHash:      expectedPrevHash,
		Hash:          expectedHash,
		Nonce:         nonce,
		Miner:         addr,
		Difficulty:    state.Difficulty,
		Reward:        reward,
	}
	state.Blockchain = append(state.Blockchain, newBlock)

	wallet.Balance += reward
	syncTokenomicsTotalsLocked()
	saveState()

	return map[string]interface{}{
		"status":                   "Bloco validado e recompensado",
		"reward":                   reward,
		"reward_eco":               reward,
		"reward_units":             strconv.FormatUint(reward.Units(), 10),
		"balance":                  wallet.Balance,
		"balance_units":            strconv.FormatUint(wallet.Balance.Units(), 10),
		"decimals":                 ECO_DECIMALS,
		"pending":                  wallet.Pending,
		"block_height":             len(state.Blockchain),
		"latest_block":             newBlock.Index,
		"block_hash":               newBlock.Hash,
		"difficulty":               state.Difficulty,
		"previous_difficulty":      oldDiff,
		"difficulty_trend":         state.DifficultyTrend,
		"last_solve_seconds":       state.LastSolveSec,
		"seconds_until_next_block": MIN_BLOCK_WAIT_SEC,
		"total_supply":             state.Tokenomics.TotalSupply,
		"circulating_supply":       state.Tokenomics.CirculatingSupply,
		"mining_pool":              state.Tokenomics.MiningPool,
		"max_supply":               MAX_SUPPLY,
	}, http.StatusOK, ""
}

// ---- PERFIL E CHAVE DE RECUPERAÇÃO DE 12 PALAVRAS ----
// Perfil: nome de exibição livre e foto pequena, editáveis só pelo dono
// da sessão. Chave de recuperação: 12 palavras sorteadas com
// aleatoriedade criptográfica, mostradas UMA vez; o servidor guarda
// somente salt + hash iterado. Quem tiver as 12 palavras recupera a
// carteira e vincula um e-mail Google novo; saldo e endereço não mudam.

var recoveryWords = strings.Fields("sol lua mar rio ceu terra fogo vento chuva neve pedra flor folha arvore fruto semente raiz tronco galho jardim campo monte vale praia ilha lago fonte ponte estrada cidade aldeia casa porta janela telhado parede quarto sala cozinha banheiro escada varanda quintal rua praca mercado loja escola livro papel caneta lapis carta mapa foto quadro relogio chave cadeado caixa bolsa mochila roupa sapato chapeu oculos guarda cachorro gato cavalo vaca porco galinha pato peixe passaro abelha borboleta formiga aranha sapo cobra lobo raposa urso leao tigre elefante girafa macaco coelho rato tartaruga baleia tubarao golfinho coruja aguia pomba cisne maca banana laranja limao uva morango manga abacaxi pera melancia mamao coco abacate cenoura batata tomate cebola alho feijao arroz milho trigo cafe leite queijo pao bolo mel sal acucar fruta verdura azul verde vermelho amarelo branco preto rosa roxo cinza marrom dourado prateado claro escuro grande pequeno alto baixo longo curto novo velho forte fraco leve pesado rapido lento quente frio doce amargo amor paz alegria sonho vida tempo dia noite manha tarde ano mes semana hora minuto segundo hoje amanha ontem sempre nunca aqui ali perto longe dentro fora cima frente tras lado meio correr andar pular nadar voar cantar dancar rir chorar falar ouvir olhar pensar sonhar acordar dormir comer beber trabalhar estudar brincar ajudar cuidar plantar colher construir abrir fechar chegar partir ficar voltar amigo familia mae pai filho filha irmao irma avo neto crianca homem mulher pessoa gente vizinho professor aluno medico artista fazendeiro pescador marinheiro piloto rei rainha principe ouro prata cobre ferro madeira vidro pano couro cristal diamante perola coral ambar jade rubi safira esmeralda topazio quartzo granito marmore argila areia barro norte sul leste oeste centro borda canto linha circulo estrela planeta cometa eclipse aurora arco iris nuvem trovao relampago neblina geada orvalho mare onda corrente cachoeira")

type pendingRecoveryKey struct {
	Salt      string
	Hash      string
	Index     string
	Words     []string // só em memória, até confirmar; nunca persiste
	Positions []int
	Expiry    int64
}

type pendingRegistration struct {
	Address   string
	Salt      string
	Hash      string
	Index     string
	Words     []string // só em memória, até confirmar; nunca persiste
	Positions []int
	Expiry    int64
}

var (
	pendingRegistrations = make(map[string]*pendingRegistration)
	pendingRecoveryKeys  = make(map[string]*pendingRecoveryKey)
	recoveryTokens       = make(map[string]struct {
		Address string
		Expiry  int64
	})
	recoveryAttempts = make(map[string]struct {
		Count       int
		LockedUntil int64
	})
	// Tentativas do login SÓ com as palavras, por IP: sem endereço
	// não dá para bloquear por carteira sem travar a vítima; o
	// bloqueio é de quem está tentando.
	phraseOnlyAttempts = make(map[string]struct {
		Count       int
		LockedUntil int64
	})
)

func normalizeRecoveryWords(words []string) string {
	parts := make([]string, 0, len(words))
	for _, w := range words {
		w = strings.ToLower(strings.TrimSpace(w))
		if w != "" {
			parts = append(parts, w)
		}
	}
	return strings.Join(parts, " ")
}

func hashRecoveryWords(saltHex, normalized string) string {
	salt, _ := hex.DecodeString(saltHex)
	h := sha256.Sum256(append(append([]byte{}, salt...), []byte(normalized)...))
	for i := 0; i < 100000; i++ {
		h = sha256.Sum256(append(h[:], salt...))
	}
	return hex.EncodeToString(h[:])
}

// recoveryIndexFor é a impressão digital da frase para localizar a
// carteira sem endereço. Domínio separado do hash de conferência.
func recoveryIndexFor(normalized string) string {
	sum := sha256.Sum256([]byte("ecopacto-phrase-index-v1\x00" + normalized))
	return hex.EncodeToString(sum[:])
}

func generateRecoveryWords() ([]string, error) {
	words := make([]string, 12)
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	for i := 0; i < 12; i++ {
		idx := int(binary.BigEndian.Uint16(buf[i*2:])) % len(recoveryWords)
		words[i] = recoveryWords[idx]
	}
	return words, nil
}

// authWalletLocked valida a credencial do dono: sessão curta do
// login (Google ou 12 palavras) OU token de aparelho do login local
// (comparando o hash). Chamar com stateMu travado.
func authWalletLocked(address, token string) *Wallet {
	w := state.Wallets[strings.TrimSpace(address)]
	if w == nil || token == "" {
		return nil
	}
	now := time.Now().Unix()
	if w.SessionToken != "" &&
		subtle.ConstantTimeCompare([]byte(w.SessionToken), []byte(token)) == 1 &&
		(w.TokenExpiry == 0 || now <= w.TokenExpiry) {
		return w
	}
	candidate := deviceTokenHash(token)
	for _, dt := range w.DeviceTokens {
		if dt.Expiry > now &&
			subtle.ConstantTimeCompare([]byte(dt.Hash), []byte(candidate)) == 1 {
			return w
		}
	}
	return nil
}

func deviceTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// pruneDeviceTokensLocked remove tokens de aparelho vencidos.
func pruneDeviceTokensLocked(w *Wallet) {
	now := time.Now().Unix()
	kept := w.DeviceTokens[:0]
	for _, dt := range w.DeviceTokens {
		if dt.Expiry > now {
			kept = append(kept, dt)
		}
	}
	w.DeviceTokens = kept
}

// issueSessionLocked cria a sessão curta (24h) de uma carteira já
// autenticada e monta a resposta padrão de login. Chamar com
// stateMu travado. Saldo, endereço e histórico não são tocados.
func issueSessionLocked(wallet *Wallet, email string) map[string]interface{} {
	tok, exp := generateSessionToken()
	wallet.SessionToken = tok
	wallet.TokenExpiry = exp
	return walletSessionResponse(wallet, email, tok, exp)
}

func walletSessionResponse(wallet *Wallet, email, token string, expiry int64) map[string]interface{} {
	return map[string]interface{}{
		"address":       wallet.Address,
		"balance":       wallet.Balance,
		"balance_units": strconv.FormatUint(wallet.Balance.Units(), 10),
		"pending":       wallet.Pending,
		"decimals":      ECO_DECIMALS,
		"name":          wallet.Name,
		"photo":         wallet.Photo,
		"has_recovery":  wallet.RecoveryHash != "",
		"email":         email,
		"session_token": token,
		"token_expiry":  expiry,
	}
}

// A conferência das 12 palavras faz hash pesado (100 mil voltas):
// ela roda FORA da trava global do estado, para uma tentativa não
// travar a rede inteira. O padrão é: foto dos dados sob trava,
// hash sem trava, registro da tentativa sob trava de novo.
// Erro sempre genérico: não revela se a carteira existe. Nunca
// loga as palavras.

type phraseCandidate struct {
	address, salt, hash, index string
}

func recordPhraseAttemptLocked(address string, ok bool) {
	if ok {
		delete(recoveryAttempts, address)
		return
	}
	att := recoveryAttempts[address]
	att.Count++
	if att.Count >= 5 {
		att.LockedUntil = time.Now().Unix() + 900
		att.Count = 0
	}
	recoveryAttempts[address] = att
}

// verifyPhrase confere endereço + 12 palavras, com bloqueio após
// 5 erros (15 min) por endereço. Devolve (confere, bloqueado).
func verifyPhrase(address string, words []string) (bool, bool) {
	stateMu.Lock()
	if recoveryAttempts[address].LockedUntil > time.Now().Unix() {
		stateMu.Unlock()
		return false, true
	}
	var cand *phraseCandidate
	if w := state.Wallets[address]; w != nil && w.RecoveryHash != "" {
		cand = &phraseCandidate{address, w.RecoverySalt, w.RecoveryHash, w.RecoveryIndex}
	}
	stateMu.Unlock()

	ok := false
	if cand != nil && len(words) == 12 {
		candidate := hashRecoveryWords(cand.salt, normalizeRecoveryWords(words))
		ok = subtle.ConstantTimeCompare([]byte(candidate), []byte(cand.hash)) == 1
	} else {
		// Mesmo custo, para o tempo não revelar se o endereço existe.
		hashRecoveryWords("00000000000000000000000000000000", normalizeRecoveryWords(words))
	}

	stateMu.Lock()
	defer stateMu.Unlock()
	// Se a chave trocou no meio da conferência, o resultado não vale.
	if ok {
		w := state.Wallets[address]
		if w == nil || w.RecoveryHash != cand.hash {
			ok = false
		} else if w.RecoveryIndex == "" {
			w.RecoveryIndex = recoveryIndexFor(normalizeRecoveryWords(words))
		}
	}
	recordPhraseAttemptLocked(address, ok)
	return ok, false
}

// verifyPhraseOnly acha a carteira SÓ pelas 12 palavras, sem
// endereço. Frases novas têm índice; frases antigas sem índice são
// conferidas contra as carteiras com chave (poucas hoje) e ganham o
// índice ao acertar. Bloqueio por IP após 5 erros. Devolve o
// ENDEREÇO achado (quem chama relê a carteira sob trava).
func verifyPhraseOnly(words []string, ip string) (string, bool) {
	stateMu.Lock()
	if phraseOnlyAttempts[ip].LockedUntil > time.Now().Unix() {
		stateMu.Unlock()
		return "", true
	}
	var indexed, legacy []phraseCandidate
	for _, w := range state.Wallets {
		if w == nil || w.RecoveryHash == "" {
			continue
		}
		c := phraseCandidate{w.Address, w.RecoverySalt, w.RecoveryHash, w.RecoveryIndex}
		if w.RecoveryIndex != "" {
			indexed = append(indexed, c)
		} else {
			legacy = append(legacy, c)
		}
	}
	stateMu.Unlock()

	found := ""
	checked := false
	if len(words) == 12 {
		normalized := normalizeRecoveryWords(words)
		index := recoveryIndexFor(normalized)
		for _, c := range indexed {
			if subtle.ConstantTimeCompare([]byte(c.index), []byte(index)) == 1 {
				checked = true
				candidate := hashRecoveryWords(c.salt, normalized)
				if subtle.ConstantTimeCompare([]byte(candidate), []byte(c.hash)) == 1 {
					found = c.address
				}
				break
			}
		}
		if found == "" {
			for _, c := range legacy {
				checked = true
				candidate := hashRecoveryWords(c.salt, normalized)
				if subtle.ConstantTimeCompare([]byte(candidate), []byte(c.hash)) == 1 {
					found = c.address
					break
				}
			}
		}
	}
	if !checked {
		hashRecoveryWords("00000000000000000000000000000000", normalizeRecoveryWords(words))
	}

	stateMu.Lock()
	defer stateMu.Unlock()
	if found != "" {
		w := state.Wallets[found]
		if w == nil || w.RecoveryHash == "" {
			found = ""
		} else {
			if w.RecoveryIndex == "" {
				w.RecoveryIndex = recoveryIndexFor(normalizeRecoveryWords(words))
			}
			delete(phraseOnlyAttempts, ip)
			delete(recoveryAttempts, found)
			return found, false
		}
	}
	att := phraseOnlyAttempts[ip]
	att.Count++
	if att.Count >= 5 {
		att.LockedUntil = time.Now().Unix() + 900
		att.Count = 0
	}
	phraseOnlyAttempts[ip] = att
	return "", false
}

const phraseGenericError = "As 12 palavras não conferem. Confira sua anotação e tente de novo."

// phraseLoginHandler: login principal pelas 12 palavras. Quem já tem
// carteira (inclusive quem entrou antes pelo Google e criou as
// palavras) cai na MESMA conta: mesmo endereço, saldo e histórico.
// Nome e senha local só são cadastrados depois, na tela, com a
// sessão que este login entrega.
func phraseLoginHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	if !limiter.allow(getClientIP(r), 10, 900) {
		http.Error(w, "Muitas tentativas. Aguarde e tente de novo.", http.StatusTooManyRequests)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		Address string `json:"address"`
		Words   string `json:"words"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Dados inválidos.", http.StatusBadRequest)
		return
	}
	address := strings.TrimSpace(req.Address)
	words := strings.Fields(strings.ToLower(strings.TrimSpace(req.Words)))
	// Endereço é opcional (clientes antigos); a tela pede SÓ as
	// 12 palavras e o servidor acha a carteira por elas. O hash
	// pesado roda fora da trava global (verifyPhrase*).
	var locked bool
	if address != "" {
		var ok bool
		ok, locked = verifyPhrase(address, words)
		if !ok {
			address = ""
		}
	} else {
		address, locked = verifyPhraseOnly(words, getClientIP(r))
	}
	if locked {
		http.Error(w, "Muitas tentativas. Aguarde alguns minutos e tente de novo.", http.StatusTooManyRequests)
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	wallet := state.Wallets[address]
	if address == "" || wallet == nil {
		http.Error(w, phraseGenericError, http.StatusUnauthorized)
		return
	}
	resp := issueSessionLocked(wallet, wallet.Email)
	saveState()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// registerStartHandler: carteira NOVA nasce pelas 12 palavras.
// Sorteia endereço e palavras e guarda só salt+hash pendente em
// memória; a carteira só é criada na confirmação. Abandonou no
// meio, nada foi criado.
func registerStartHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	if !limiter.allow(getClientIP(r), 10, 900) {
		http.Error(w, "Muitas tentativas. Aguarde e tente de novo.", http.StatusTooManyRequests)
		return
	}
	words, err := generateRecoveryWords()
	if err != nil {
		http.Error(w, "Não consegui gerar as palavras agora. Tente de novo.", http.StatusInternalServerError)
		return
	}
	saltBytes := make([]byte, 16)
	addrBytes := make([]byte, 12)
	idBytes := make([]byte, 24)
	if _, err := rand.Read(saltBytes); err != nil {
		http.Error(w, "Não consegui gerar as palavras agora. Tente de novo.", http.StatusInternalServerError)
		return
	}
	if _, err := rand.Read(addrBytes); err != nil {
		http.Error(w, "Não consegui gerar as palavras agora. Tente de novo.", http.StatusInternalServerError)
		return
	}
	if _, err := rand.Read(idBytes); err != nil {
		http.Error(w, "Não consegui gerar as palavras agora. Tente de novo.", http.StatusInternalServerError)
		return
	}
	salt := hex.EncodeToString(saltBytes)
	address := "ECO_" + hex.EncodeToString(addrBytes)
	pendingID := hex.EncodeToString(idBytes)
	positions := pickConfirmPositions()
	stateMu.Lock()
	// Limpa cadastros pendentes vencidos para o mapa não crescer.
	now := time.Now().Unix()
	for id, pr := range pendingRegistrations {
		if now > pr.Expiry {
			delete(pendingRegistrations, id)
		}
	}
	if state.Wallets[address] != nil {
		stateMu.Unlock()
		http.Error(w, "Não consegui gerar as palavras agora. Tente de novo.", http.StatusInternalServerError)
		return
	}
	pendingRegistrations[pendingID] = &pendingRegistration{
		Address: address, Salt: salt,
		Hash:      hashRecoveryWords(salt, normalizeRecoveryWords(words)),
		Index:     recoveryIndexFor(normalizeRecoveryWords(words)),
		Words:     words,
		Positions: positions,
		Expiry:    now + 600,
	}
	stateMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"pending_id": pendingID, "address": address,
		"words": words, "confirm_positions": positions,
	})
}

// pickConfirmPositions sorteia 3 posições distintas para confirmar
// que a pessoa anotou as palavras.
func pickConfirmPositions() []int {
	posSet := make(map[int]bool)
	positions := []int{}
	posBuf := make([]byte, 32)
	rand.Read(posBuf)
	for i := 0; len(positions) < 3 && i < len(posBuf); i++ {
		p := int(posBuf[i]) % 12
		if !posSet[p] {
			posSet[p] = true
			positions = append(positions, p)
		}
	}
	for len(positions) < 3 {
		for p := 0; p < 12 && len(positions) < 3; p++ {
			if !posSet[p] {
				posSet[p] = true
				positions = append(positions, p)
			}
		}
	}
	sort.Ints(positions)
	return positions
}

// registerConfirmHandler: confirma as 3 palavras e SÓ ENTÃO cria a
// carteira (saldo zero, sem e-mail), já com o hash das palavras.
// Depois disso a tela pede nome e senha local — sempre depois das
// palavras, nunca antes.
func registerConfirmHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	if !limiter.allow(getClientIP(r), 20, 900) {
		http.Error(w, "Muitas tentativas. Aguarde e tente de novo.", http.StatusTooManyRequests)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		PendingID string   `json:"pending_id"`
		Answers   []string `json:"answers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Dados inválidos.", http.StatusBadRequest)
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	pending := pendingRegistrations[strings.TrimSpace(req.PendingID)]
	if pending == nil || time.Now().Unix() > pending.Expiry {
		delete(pendingRegistrations, strings.TrimSpace(req.PendingID))
		http.Error(w, "O cadastro expirou. Comece de novo para gerar palavras novas.", http.StatusBadRequest)
		return
	}
	if len(req.Answers) != len(pending.Positions) {
		http.Error(w, "Confira as palavras e tente de novo.", http.StatusBadRequest)
		return
	}
	for i, pos := range pending.Positions {
		if strings.ToLower(strings.TrimSpace(req.Answers[i])) != pending.Words[pos] {
			http.Error(w, "Uma palavra não confere. Veja sua anotação e tente de novo.", http.StatusBadRequest)
			return
		}
	}
	if state.Wallets[pending.Address] != nil {
		delete(pendingRegistrations, strings.TrimSpace(req.PendingID))
		http.Error(w, "Não consegui concluir o cadastro. Comece de novo.", http.StatusConflict)
		return
	}
	wallet := &Wallet{
		Address:       pending.Address,
		Balance:       0,
		Name:          "Usuário ECO",
		RecoverySalt:  pending.Salt,
		RecoveryHash:  pending.Hash,
		RecoveryIndex: pending.Index,
	}
	state.Wallets[wallet.Address] = wallet
	delete(pendingRegistrations, strings.TrimSpace(req.PendingID))
	resp := issueSessionLocked(wallet, "")
	resp["is_new_wallet"] = true
	saveState()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// deviceTokenCreateHandler cadastra o login local deste aparelho:
// exige sessão válida (que só existe depois das 12 palavras ou da
// migração pelo Google) e entrega um token de aparelho revogável e
// expirável (30 dias). Cadastrar de novo REVOGA os tokens de
// aparelho anteriores da conta. A tela cifra este token com a senha
// local; o servidor guarda só o hash.
func deviceTokenCreateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		Address      string `json:"address"`
		SessionToken string `json:"session_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	wallet := authWalletLocked(req.Address, sessionTokenFromRequest(r, req.SessionToken))
	if wallet == nil {
		http.Error(w, "Sessão expirada ou inválida. Faça login novamente.", http.StatusUnauthorized)
		return
	}
	if wallet.RecoveryHash == "" {
		http.Error(w, "Crie e confirme suas 12 palavras antes de cadastrar nome e senha.", http.StatusConflict)
		return
	}
	tokenBytes := make([]byte, 32)
	idBytes := make([]byte, 8)
	if _, err := rand.Read(tokenBytes); err != nil {
		http.Error(w, "Não consegui cadastrar este aparelho agora. Tente de novo.", http.StatusInternalServerError)
		return
	}
	rand.Read(idBytes)
	token := "eco_dev_" + hex.EncodeToString(tokenBytes)
	expiry := time.Now().Unix() + 30*86400
	// Recadastrar revoga o(s) token(s) anterior(es) da conta.
	wallet.DeviceTokens = []DeviceToken{{
		ID: hex.EncodeToString(idBytes), Hash: deviceTokenHash(token),
		Created: time.Now().Unix(), Expiry: expiry,
	}}
	saveState()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"device_token": token, "token_expiry": expiry,
	})
}

// deviceTokenRevokeHandler remove o login local: revoga todos os
// tokens de aparelho da conta. Exige credencial válida.
func deviceTokenRevokeHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		Address      string `json:"address"`
		SessionToken string `json:"session_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	wallet := authWalletLocked(req.Address, sessionTokenFromRequest(r, req.SessionToken))
	if wallet == nil {
		http.Error(w, "Sessão expirada ou inválida. Faça login novamente.", http.StatusUnauthorized)
		return
	}
	wallet.DeviceTokens = nil
	saveState()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"revoked": true})
}

// authSessionHandler confere a credencial (sessão ou token de
// aparelho destravado pela senha local) e devolve os dados da
// carteira. Token revogado/vencido: 401 e a tela volta para as
// 12 palavras.
func authSessionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		Address      string `json:"address"`
		SessionToken string `json:"session_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	token := sessionTokenFromRequest(r, req.SessionToken)
	stateMu.Lock()
	defer stateMu.Unlock()
	wallet := authWalletLocked(req.Address, token)
	if wallet == nil {
		http.Error(w, "Sessão expirada ou inválida. Faça login novamente.", http.StatusUnauthorized)
		return
	}
	expiry := wallet.TokenExpiry
	if strings.HasPrefix(token, "eco_dev_") {
		candidate := deviceTokenHash(token)
		for _, dt := range wallet.DeviceTokens {
			if subtle.ConstantTimeCompare([]byte(dt.Hash), []byte(candidate)) == 1 {
				expiry = dt.Expiry
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(walletSessionResponse(wallet, wallet.Email, token, expiry))
}

func sessionTokenFromRequest(r *http.Request, bodyToken string) string {
	token := strings.TrimSpace(bodyToken)
	if token == "" {
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
			token = strings.TrimSpace(authHdr[7:])
		}
	}
	return token
}

func sanitizeDisplayName(name string) string {
	name = strings.TrimSpace(name)
	var b strings.Builder
	for _, ch := range name {
		if ch == '<' || ch == '>' || ch < 32 {
			continue
		}
		b.WriteRune(ch)
	}
	runes := []rune(strings.TrimSpace(b.String()))
	if len(runes) > 40 {
		runes = runes[:40]
	}
	return strings.TrimSpace(string(runes))
}

func validProfilePhoto(photo string) bool {
	if photo == "" {
		return true
	}
	var prefix, magic string
	switch {
	case strings.HasPrefix(photo, "data:image/png;base64,"):
		prefix, magic = "data:image/png;base64,", "\x89PNG"
	case strings.HasPrefix(photo, "data:image/jpeg;base64,"):
		prefix, magic = "data:image/jpeg;base64,", "\xff\xd8\xff"
	case strings.HasPrefix(photo, "data:image/webp;base64,"):
		prefix, magic = "data:image/webp;base64,", "RIFF"
	default:
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(photo, prefix))
	if err != nil || len(raw) == 0 || len(raw) > 60*1024 {
		return false
	}
	return strings.HasPrefix(string(raw), magic)
}

func profileHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128*1024)
	var req struct {
		Address      string `json:"address"`
		SessionToken string `json:"session_token"`
		Name         string `json:"name"`
		Photo        string `json:"photo"`
		PhotoSet     bool   `json:"photo_set"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	name := sanitizeDisplayName(req.Name)
	if name == "" {
		http.Error(w, "Digite um nome para o perfil.", http.StatusBadRequest)
		return
	}
	if req.PhotoSet && !validProfilePhoto(req.Photo) {
		http.Error(w, "Foto inválida ou grande demais. Use uma imagem pequena.", http.StatusBadRequest)
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	wallet := authWalletLocked(req.Address, sessionTokenFromRequest(r, req.SessionToken))
	if wallet == nil {
		http.Error(w, "Sessão expirada ou inválida. Faça login novamente.", http.StatusUnauthorized)
		return
	}
	wallet.Name = name
	if req.PhotoSet {
		wallet.Photo = req.Photo
	}
	saveState()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"address": wallet.Address, "name": wallet.Name, "photo": wallet.Photo,
		"has_recovery": wallet.RecoveryHash != "",
	})
}

func recoveryCreateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		Address      string `json:"address"`
		SessionToken string `json:"session_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	wallet := authWalletLocked(req.Address, sessionTokenFromRequest(r, req.SessionToken))
	if wallet == nil {
		http.Error(w, "Sessão expirada ou inválida. Faça login novamente.", http.StatusUnauthorized)
		return
	}
	if wallet.RecoveryHash != "" {
		http.Error(w, "Esta carteira já tem chave de recuperação.", http.StatusConflict)
		return
	}
	issuePendingRecoveryKey(w, wallet)
}

// issuePendingRecoveryKey sorteia 12 palavras novas e guarda só o
// salt+hash pendente em memória. A chave atual da carteira (se houver)
// continua valendo até a confirmação das 3 palavras em
// /recovery/confirm; só então o hash é trocado e a antiga deixa de
// valer. Saldo, endereço e histórico nunca são tocados aqui.
// Chamar com stateMu travado.
func issuePendingRecoveryKey(w http.ResponseWriter, wallet *Wallet) {
	words, err := generateRecoveryWords()
	if err != nil {
		http.Error(w, "Não consegui gerar a chave agora. Tente de novo.", http.StatusInternalServerError)
		return
	}
	saltBytes := make([]byte, 16)
	if _, err := rand.Read(saltBytes); err != nil {
		http.Error(w, "Não consegui gerar a chave agora. Tente de novo.", http.StatusInternalServerError)
		return
	}
	salt := hex.EncodeToString(saltBytes)
	positions := pickConfirmPositions()
	pendingRecoveryKeys[wallet.Address] = &pendingRecoveryKey{
		Salt: salt, Hash: hashRecoveryWords(salt, normalizeRecoveryWords(words)),
		Index: recoveryIndexFor(normalizeRecoveryWords(words)),
		Words: words, Positions: positions, Expiry: time.Now().Unix() + 600,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"words": words, "confirm_positions": positions,
	})
}

// recoveryRegenerateHandler gera uma chave NOVA para quem já tem uma
// (perdeu o papel). Exige reconfirmação de identidade: login Google
// fresco, validado no servidor, do mesmo e-mail vinculado à carteira
// da sessão. A chave antiga continua valendo até confirmar as 3
// palavras da nova; confirmou, a antiga deixa de valer na hora.
// Saldo, endereço e histórico ficam intactos — a chave é só a porta.
func recoveryRegenerateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var req struct {
		Address      string `json:"address"`
		SessionToken string `json:"session_token"`
		Credential   string `json:"credential"`
		Words        string `json:"words"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	// Confirmação de identidade: Google fresco do dono OU as 12
	// palavras atuais (para quem já entra só pelas palavras).
	gEmail := ""
	if strings.TrimSpace(req.Credential) != "" {
		email, _, ok := verifyGoogleCredentialFn(req.Credential)
		if !ok || email == "" {
			http.Error(w, "Token Google inválido ou expirado. Entre com sua conta Google de novo.", http.StatusUnauthorized)
			return
		}
		gEmail = email
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	wallet := authWalletLocked(req.Address, sessionTokenFromRequest(r, req.SessionToken))
	if wallet == nil {
		http.Error(w, "Sessão expirada ou inválida. Faça login novamente.", http.StatusUnauthorized)
		return
	}
	if wallet.RecoveryHash == "" {
		http.Error(w, "Esta carteira ainda não tem chave. Crie a primeira chave de recuperação.", http.StatusConflict)
		return
	}
	if gEmail != "" {
		// O Google fresco tem que ser do dono: mesmo e-mail vinculado.
		if state.Emails[gEmail] != wallet.Address && !strings.EqualFold(wallet.Email, gEmail) {
			http.Error(w, "Esta conta Google não é a dona desta carteira. Entre com o e-mail vinculado para gerar uma chave nova.", http.StatusForbidden)
			return
		}
	} else {
		words := strings.Fields(strings.ToLower(strings.TrimSpace(req.Words)))
		addr := wallet.Address
		stateMu.Unlock()
		ok, locked := verifyPhrase(addr, words)
		stateMu.Lock()
		wallet = authWalletLocked(req.Address, sessionTokenFromRequest(r, req.SessionToken))
		if wallet == nil {
			http.Error(w, "Sessão expirada ou inválida. Faça login novamente.", http.StatusUnauthorized)
			return
		}
		if locked {
			http.Error(w, "Muitas tentativas. Aguarde alguns minutos e tente de novo.", http.StatusTooManyRequests)
			return
		}
		if !ok {
			http.Error(w, "Para gerar uma chave nova, confirme com sua conta Google ou com suas 12 palavras atuais.", http.StatusUnauthorized)
			return
		}
	}
	issuePendingRecoveryKey(w, wallet)
}

func recoveryConfirmHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		Address      string   `json:"address"`
		SessionToken string   `json:"session_token"`
		Answers      []string `json:"answers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	wallet := authWalletLocked(req.Address, sessionTokenFromRequest(r, req.SessionToken))
	if wallet == nil {
		http.Error(w, "Sessão expirada ou inválida. Faça login novamente.", http.StatusUnauthorized)
		return
	}
	pending := pendingRecoveryKeys[wallet.Address]
	if pending == nil || time.Now().Unix() > pending.Expiry {
		delete(pendingRecoveryKeys, wallet.Address)
		http.Error(w, "A chave expirou. Gere uma nova.", http.StatusBadRequest)
		return
	}
	if len(req.Answers) != len(pending.Positions) {
		http.Error(w, "Confira as palavras e tente de novo.", http.StatusBadRequest)
		return
	}
	for i, pos := range pending.Positions {
		if strings.ToLower(strings.TrimSpace(req.Answers[i])) != pending.Words[pos] {
			http.Error(w, "Uma palavra não confere. Veja sua anotação e tente de novo.", http.StatusBadRequest)
			return
		}
	}
	wallet.RecoverySalt = pending.Salt
	wallet.RecoveryHash = pending.Hash
	wallet.RecoveryIndex = pending.Index
	// Palavras novas: o login local antigo deixa de valer e a pessoa
	// recadastra nome e senha depois de confirmar. Saldo intacto.
	wallet.DeviceTokens = nil
	delete(pendingRecoveryKeys, wallet.Address)
	saveState()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"has_recovery": true})
}

func recoveryVerifyHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	if !limiter.allow(getClientIP(r), 10, 900) {
		http.Error(w, "Muitas tentativas. Aguarde e tente de novo.", http.StatusTooManyRequests)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		Address string `json:"address"`
		Words   string `json:"words"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Dados inválidos.", http.StatusBadRequest)
		return
	}
	address := strings.TrimSpace(req.Address)
	words := strings.Fields(strings.ToLower(strings.TrimSpace(req.Words)))
	var locked bool
	if address != "" {
		var ok bool
		ok, locked = verifyPhrase(address, words)
		if !ok {
			address = ""
		}
	} else {
		address, locked = verifyPhraseOnly(words, getClientIP(r))
	}
	if locked {
		http.Error(w, "Muitas tentativas. Aguarde alguns minutos e tente de novo.", http.StatusTooManyRequests)
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	wallet := state.Wallets[address]
	if address == "" || wallet == nil {
		http.Error(w, phraseGenericError, http.StatusUnauthorized)
		return
	}
	tok, _ := generateSessionToken()
	recoveryTokens[tok] = struct {
		Address string
		Expiry  int64
	}{Address: wallet.Address, Expiry: time.Now().Unix() + 900}
	saveState()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"recovery_token": tok})
}

func recoveryLinkHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var req struct {
		RecoveryToken string `json:"recovery_token"`
		Credential    string `json:"credential"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	email, _, ok := verifyGoogleCredentialFn(req.Credential)
	if !ok || email == "" {
		http.Error(w, "Token Google inválido ou expirado", http.StatusUnauthorized)
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	entry, exists := recoveryTokens[strings.TrimSpace(req.RecoveryToken)]
	if !exists || time.Now().Unix() > entry.Expiry {
		http.Error(w, "Recuperação expirada. Digite as 12 palavras de novo.", http.StatusUnauthorized)
		return
	}
	if other, taken := state.Emails[email]; taken && other != entry.Address {
		http.Error(w, "Este e-mail já está vinculado a outra carteira.", http.StatusConflict)
		return
	}
	// Remove e-mails antigos desta carteira (exceto masters da admin,
	// que o servidor sempre mantém) e vincula o novo.
	for e, addr := range state.Emails {
		if addr == entry.Address && !isMasterEmail(e) {
			delete(state.Emails, e)
		}
	}
	state.Emails[email] = entry.Address
	if wallet := state.Wallets[entry.Address]; wallet != nil {
		wallet.Email = email
		wallet.SessionToken = ""
		wallet.TokenExpiry = 0
		wallet.DeviceTokens = nil
	}
	delete(recoveryTokens, strings.TrimSpace(req.RecoveryToken))
	saveState()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"address": entry.Address, "email": email})
}

// Pacote do minerador CLI embutido no binário do servidor: a imagem
// final da Railway só leva o executável `out`, sem as pastas web/ e
// minerador_cli/, então ler arquivo do disco em produção dá 404.
// O buildCommand (railway.json) compila o minerador Windows para
// minerador_embed.exe ANTES de compilar o servidor, e o go:embed
// coloca esse executável dentro do `out`. No repositório,
// minerador_embed.exe é só um marcador de texto; sem o build, o
// download responde 404 em vez de entregar arquivo errado ou o
// launcher antigo.

//go:embed minerador_embed.exe
var mineradorCLIExe []byte

//go:embed minerador_cli/minerador.bat
var mineradorCLIBat []byte

//go:embed minerador_cli/config.exemplo.json
var mineradorCLIConfig []byte

//go:embed minerador_cli/LEIA-ME.txt
var mineradorCLILeiaMe []byte

// mineradorCLIZip monta o pacote do minerador CLI Windows:
// minerador.exe, minerador.bat, config.json e LEIA-ME.txt.
func mineradorCLIZip(exe []byte) ([]byte, error) {
	if len(exe) < 2 || exe[0] != 'M' || exe[1] != 'Z' {
		return nil, fmt.Errorf("minerador.exe embutido invalido")
	}
	parts := []struct {
		zipName string
		data    []byte
	}{
		{"minerador.exe", exe},
		{"minerador.bat", mineradorCLIBat},
		{"config.json", mineradorCLIConfig},
		{"LEIA-ME.txt", mineradorCLILeiaMe},
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, part := range parts {
		header := &zip.FileHeader{Name: part.zipName, Method: zip.Deflate, Modified: time.Now()}
		f, err := zw.CreateHeader(header)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write(part.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func serveMineradorCLI(w http.ResponseWriter) {
	data, err := mineradorCLIZip(mineradorCLIExe)
	if err != nil {
		http.Error(w, "Minerador CLI ainda não está disponível no servidor", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=ecopacto-minerador-cli-windows.zip")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

// ---- FULL NODE (fase 2) ----
// Endpoints para full nodes sincronizarem, anunciarem presença e
// repassarem blocos. O node valida a cadeia sozinho no PC da pessoa;
// aqui o servidor só entrega blocos, lista pares recentes e aceita
// bloco repassado passando pela MESMA validação da mineração.
// Saldos e transferências continuam coordenados por este servidor
// central nesta fase (mainnet beta), sem mudança de emissão/login.

type nodePeer struct {
	NodeID      string `json:"node_id"`
	Height      int    `json:"height"`
	LatestBlock int    `json:"latest_block"`
	TipHash     string `json:"tip_hash"`
	PublicURL   string `json:"public_url,omitempty"`
	LastSeen    int64  `json:"last_seen"`
	// Identidade assinada do node: o ID deriva da chave pública e o
	// anúncio vai assinado, para ninguém anunciar no nome de outro
	// nem encher a lista com IDs inventados sem custo de chave.
	PublicKey string `json:"public_key,omitempty"`
	Timestamp int64  `json:"timestamp,omitempty"`
	Signature string `json:"signature,omitempty"`
	IP        string `json:"-"` // origem do anúncio, só para limitar por IP
}

// nodeIDForPublicKey: NODE_ + 16 hex do hash da chave pública.
func nodeIDForPublicKey(pub []byte) string {
	sum := sha256.Sum256(pub)
	return "NODE_" + hex.EncodeToString(sum[:])[:16]
}

func nodeAnnouncePayload(p nodePeer) []byte {
	return []byte(fmt.Sprintf("ecopacto-node-announce-v1|%s|%d|%d|%s|%s|%d",
		p.NodeID, p.Height, p.LatestBlock, p.TipHash, p.PublicURL, p.Timestamp))
}

func verifyNodeAnnounce(p nodePeer) bool {
	pub, err := hex.DecodeString(p.PublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	if p.NodeID != nodeIDForPublicKey(pub) {
		return false
	}
	now := time.Now().Unix()
	if p.Timestamp < now-300 || p.Timestamp > now+300 {
		return false
	}
	sig, err := hex.DecodeString(p.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pub), nodeAnnouncePayload(p), sig)
}

var (
	nodePeersMu sync.Mutex
	nodePeers   = make(map[string]nodePeer)
)

func activeNodeCount() int {
	nodePeersMu.Lock()
	defer nodePeersMu.Unlock()
	cutoff := time.Now().Unix() - 120
	count := 0
	for id, p := range nodePeers {
		if p.LastSeen < cutoff {
			delete(nodePeers, id)
			continue
		}
		count++
	}
	return count
}

func validNodeID(id string) bool {
	if len(id) < 6 || len(id) > 64 || !strings.HasPrefix(id, "NODE_") {
		return false
	}
	for _, c := range id[5:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// validPublicURL aceita só URL pública de verdade para anúncio de
// par: http/https, sem usuário/senha embutidos, e nunca endereço
// privado/local/interno — senão um anúncio falso faria o PC de quem
// roda node chamar endereço interno escolhido pelo atacante.
func validPublicURL(u string) bool {
	if u == "" {
		return true
	}
	if len(u) > 200 {
		return false
	}
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".lan") ||
		strings.HasSuffix(host, ".home") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return isPublicIP(ip)
	}
	return strings.Contains(host, ".")
}

// isPublicIP: só IP público de verdade (fora de faixas privadas,
// loopback, link-local, CGNAT, multicast e reservadas).
func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		// CGNAT 100.64.0.0/10 e documentação/reservado simples.
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return false
		}
		if ip4[0] == 0 || ip4[0] >= 240 {
			return false
		}
	}
	return true
}

// Pacote do full node embutido no binário, igual ao minerador CLI:
// a imagem final da Railway só leva o executável `out`.
//
//go:embed node_embed.exe
var nodeExe []byte

//go:embed full_node/node.bat
var nodeBat []byte

//go:embed full_node/config.exemplo.json
var nodeConfig []byte

//go:embed full_node/LEIA-ME.txt
var nodeLeiaMe []byte

func nodeZip(exe []byte) ([]byte, error) {
	if len(exe) < 2 || exe[0] != 'M' || exe[1] != 'Z' {
		return nil, fmt.Errorf("ecopacto-node.exe embutido invalido")
	}
	parts := []struct {
		zipName string
		data    []byte
	}{
		{"ecopacto-node.exe", exe},
		{"node.bat", nodeBat},
		{"config.json", nodeConfig},
		{"LEIA-ME.txt", nodeLeiaMe},
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, part := range parts {
		header := &zip.FileHeader{Name: part.zipName, Method: zip.Deflate, Modified: time.Now()}
		f, err := zw.CreateHeader(header)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write(part.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func serveNodePackage(w http.ResponseWriter) {
	data, err := nodeZip(nodeExe)
	if err != nil {
		http.Error(w, "Full node ainda não está disponível no servidor", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=ecopacto-full-node-windows.zip")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

func registerNodeRoutes(mux *http.ServeMux) {
	// Blocos para sincronizar: GET /node/blocks?from=N&limit=500
	mux.HandleFunc("/node/blocks", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Use GET", http.StatusMethodNotAllowed)
			return
		}
		if !limiter.allow(getClientIP(r)+":nodeblocks", 120, 60) {
			http.Error(w, "Muitas requisições. Aguarde um pouco.", http.StatusTooManyRequests)
			return
		}
		from, _ := strconv.Atoi(r.URL.Query().Get("from"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if from < 0 {
			from = 0
		}
		if limit <= 0 || limit > 500 {
			limit = 500
		}
		stateMu.Lock()
		blocks := []Block{}
		if from < len(state.Blockchain) {
			end := from + limit
			if end > len(state.Blockchain) {
				end = len(state.Blockchain)
			}
			blocks = append(blocks, state.Blockchain[from:end]...)
		}
		tip := "0"
		if len(state.Blockchain) > 0 {
			tip = state.Blockchain[len(state.Blockchain)-1].Hash
		}
		height := len(state.Blockchain)
		stateMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"blocks": blocks, "height": height, "tip_hash": tip,
		})
	})

	// Pares anunciados nos últimos 2 minutos (descoberta via semente,
	// sem exigir abrir porta no roteador de ninguém).
	mux.HandleFunc("/node/peers", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Use GET", http.StatusMethodNotAllowed)
			return
		}
		nodePeersMu.Lock()
		cutoff := time.Now().Unix() - 120
		peers := []nodePeer{}
		for id, p := range nodePeers {
			if p.LastSeen < cutoff {
				delete(nodePeers, id)
				continue
			}
			peers = append(peers, p)
		}
		nodePeersMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"peers": peers})
	})

	mux.HandleFunc("/node/announce", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Use POST", http.StatusMethodNotAllowed)
			return
		}
		if !limiter.allow(getClientIP(r)+":nodeannounce", 60, 60) {
			http.Error(w, "Muitas requisições. Aguarde um pouco.", http.StatusTooManyRequests)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
		var p nodePeer
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || !validNodeID(p.NodeID) ||
			!validPublicURL(p.PublicURL) || !verifyNodeAnnounce(p) {
			http.Error(w, "Anúncio de node inválido", http.StatusBadRequest)
			return
		}
		if p.Height < 0 || p.Height > 100000000 || len(p.TipHash) > 64 {
			http.Error(w, "Anúncio de node inválido", http.StatusBadRequest)
			return
		}
		p.LastSeen = time.Now().Unix()
		p.IP = getClientIP(r)
		nodePeersMu.Lock()
		// Limpa vencidos e limita: no máximo 5 nodes por IP e 200 no
		// total, para anúncio falso não encher a lista de pares.
		cutoff := time.Now().Unix() - 120
		sameIP := 0
		for id, old := range nodePeers {
			if old.LastSeen < cutoff {
				delete(nodePeers, id)
				continue
			}
			if old.IP == p.IP && id != p.NodeID {
				sameIP++
			}
		}
		if _, exists := nodePeers[p.NodeID]; exists || (len(nodePeers) < 200 && sameIP < 5) {
			nodePeers[p.NodeID] = p
		}
		nodePeersMu.Unlock()
		stateMu.Lock()
		height := len(state.Blockchain)
		stateMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "height": height})
	})

	// Bloco repassado por um node: passa pela mesma validação da
	// mineração. Bloco já conhecido responde ok; recompensa fora da
	// regra é recusada antes de qualquer crédito.
	mux.HandleFunc("/node/block", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Use POST", http.StatusMethodNotAllowed)
			return
		}
		if !limiter.allow(getClientIP(r)+":nodeblock", 60, 60) {
			http.Error(w, "Muitas requisições. Aguarde um pouco.", http.StatusTooManyRequests)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 256*1024)
		var req struct {
			Block Block `json:"block"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Bloco inválido", http.StatusBadRequest)
			return
		}
		b := req.Block
		stateMu.Lock()
		defer stateMu.Unlock()
		if b.Index >= 0 && b.Index < len(state.Blockchain) {
			if strings.EqualFold(state.Blockchain[b.Index].Hash, b.Hash) {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]interface{}{
					"ok": true, "known": true, "height": len(state.Blockchain),
				})
				return
			}
			http.Error(w, "Bloco recusado: bifurcação nessa altura", http.StatusConflict)
			return
		}
		syncTokenomicsTotalsLocked()
		if b.Reward != getCurrentBlockReward() {
			http.Error(w, "Bloco recusado: recompensa fora da regra", http.StatusBadRequest)
			return
		}
		workTs := b.WorkTimestamp
		if workTs == 0 {
			workTs = b.Timestamp
		}
		res, code, errMsg := processMinedBlockLocked(
			b.Miner, b.Index, b.PrevHash, workTs, b.Nonce, b.Hash, 0, time.Now().Unix(),
		)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if res != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"ok": true, "height": len(state.Blockchain), "block_hash": res["block_hash"],
			})
		} else {
			json.NewEncoder(w).Encode(map[string]string{"error": errMsg})
		}
	})

	// Chave PÚBLICA que assina bloco de transferência: o full node
	// busca aqui (semente, HTTPS), guarda na cópia local e usa para
	// recusar bloco de transferência falso vindo de par.
	mux.HandleFunc("/node/tx-pubkey", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Use GET", http.StatusMethodNotAllowed)
			return
		}
		pub := txSigningPublicKeyHex()
		if pub == "" {
			http.Error(w, "Assinatura de transferência ainda não configurada", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"algorithm": "ed25519", "public_key": pub,
		})
	})

	mux.HandleFunc("/download-node", func(w http.ResponseWriter, r *http.Request) {
		serveNodePackage(w)
	})
}

func setupRouter() http.Handler {
	mux := http.NewServeMux()
	registerNodeRoutes(mux)
	mux.HandleFunc("/login", loginHandler)
	mux.HandleFunc("/auth/phrase-login", phraseLoginHandler)
	mux.HandleFunc("/auth/register/start", registerStartHandler)
	mux.HandleFunc("/auth/register/confirm", registerConfirmHandler)
	mux.HandleFunc("/auth/device-token", deviceTokenCreateHandler)
	mux.HandleFunc("/auth/device-token/revoke", deviceTokenRevokeHandler)
	mux.HandleFunc("/auth/session", authSessionHandler)
	mux.HandleFunc("/send", sendHandler)
	mux.HandleFunc("/profile", profileHandler)
	mux.HandleFunc("/recovery/create", recoveryCreateHandler)
	mux.HandleFunc("/recovery/regenerate", recoveryRegenerateHandler)
	mux.HandleFunc("/recovery/confirm", recoveryConfirmHandler)
	mux.HandleFunc("/recovery/verify", recoveryVerifyHandler)
	mux.HandleFunc("/recovery/link", recoveryLinkHandler)

	// Nunca expõe e-mail nem token de sessão na consulta pública de carteira
	mux.HandleFunc("/wallet", func(w http.ResponseWriter, r *http.Request) {
		addr := strings.TrimSpace(r.URL.Query().Get("address"))
		stateMu.Lock()
		wallet := state.Wallets[addr]
		var resp interface{}
		if wallet != nil {
			resp = map[string]interface{}{
				"address":       wallet.Address,
				"balance":       wallet.Balance,
				"balance_units": strconv.FormatUint(wallet.Balance.Units(), 10),
				"pending":       wallet.Pending,
				"decimals":      ECO_DECIMALS,
				"name":          wallet.Name,
				"photo":         wallet.Photo,
				"has_recovery":  wallet.RecoveryHash != "",
				"is_admin":      wallet.Address == ADMIN_WALLET_ADDR,
			}
		}
		stateMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("/tokenomics", func(w http.ResponseWriter, r *http.Request) {
		stateMu.Lock()
		syncTokenomicsTotalsLocked()
		resp := state.Tokenomics
		stateMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("/network", func(w http.ResponseWriter, r *http.Request) {
		stateMu.Lock()
		stats := getNetworkStatsLocked()
		stateMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(stats)
	})

	// Retorna o trabalho atual do bloco + espera até o próximo + alvo de dificuldade
	mux.HandleFunc("/mine/work", func(w http.ResponseWriter, r *http.Request) {
		addr := strings.TrimSpace(r.URL.Query().Get("address"))
		nowUnix := time.Now().Unix()

		stateMu.Lock()
		syncTokenomicsTotalsLocked()
		diff := getNetworkDifficultyLocked()
		target := targetForDifficulty(diff)
		prevHash := "0"
		latestIdx := 0
		if len(state.Blockchain) > 0 {
			last := state.Blockchain[len(state.Blockchain)-1]
			prevHash = last.Hash
			latestIdx = last.Index
		}
		walletExists := false
		if addr != "" {
			walletExists = state.Wallets[addr] != nil
		}
		waitSec := secondsUntilNextBlockLocked(nowUnix)
		resp := map[string]interface{}{
			"next_index":       len(state.Blockchain),
			"latest_block":     latestIdx,
			"prev_hash":        prevHash,
			"difficulty":       diff,
			"difficulty_trend": state.DifficultyTrend,
			"target_uint64":    strconv.FormatUint(target, 10),
			// "reward" inteiro (piso) mantém o minerador ANTIGO funcionando:
			// ele lê reward como inteiro e quebraria com 2.5. O valor exato
			// vai em reward_eco/reward_units e é o creditado no saldo.
			"reward":                 state.Tokenomics.BlockReward.Units() / ECO_SCALE,
			"reward_eco":             state.Tokenomics.BlockReward,
			"reward_units":           strconv.FormatUint(state.Tokenomics.BlockReward.Units(), 10),
			"decimals":               ECO_DECIMALS,
			"wait_seconds":           waitSec,
			"block_interval_seconds": BLOCK_INTERVAL_SEC,
			"server_time":            nowUnix,
			"wallet_exists":          walletExists,
			"mining_pool":            state.Tokenomics.MiningPool,
			"total_supply":           state.Tokenomics.TotalSupply,
			"circulating_supply":     state.Tokenomics.CirculatingSupply,
		}
		stateMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("/mine/submit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Use POST com prova de trabalho (PoW) válida", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8*1024)

		clientIP := getClientIP(r)
		if !limiter.allow(clientIP, 30, 60) {
			http.Error(w, "Muitas requisições de mineração. Aguarde antes de tentar novamente.", http.StatusTooManyRequests)
			return
		}

		var req struct {
			Address   string `json:"address"`
			Index     int    `json:"index"`
			PrevHash  string `json:"prev_hash"`
			Timestamp int64  `json:"timestamp"`
			Nonce     uint64 `json:"nonce"`
			Hash      string `json:"hash"`
			Hashrate  uint64 `json:"hashrate"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "JSON inválido", http.StatusBadRequest)
			return
		}

		stateMu.Lock()
		res, code, errMsg := processMinedBlockLocked(
			req.Address, req.Index, req.PrevHash, req.Timestamp, req.Nonce, req.Hash, req.Hashrate, time.Now().Unix(),
		)
		stateMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if res != nil {
			json.NewEncoder(w).Encode(res)
		} else {
			json.NewEncoder(w).Encode(map[string]string{"error": errMsg})
		}
	})

	mux.HandleFunc("/history", func(w http.ResponseWriter, r *http.Request) {
		stateMu.Lock()
		blocks := append([]Block(nil), state.Blockchain...)
		stateMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(blocks)
	})

	mux.HandleFunc("/explorer/recent", func(w http.ResponseWriter, r *http.Request) {
		stateMu.Lock()
		stats := getNetworkStatsLocked()

		recentBlocks := make([]Block, 0, 20)
		recentTxs := make([]map[string]interface{}, 0, 20)
		for i := len(state.Blockchain) - 1; i >= 0; i-- {
			b := state.Blockchain[i]
			if len(recentBlocks) < 20 {
				recentBlocks = append(recentBlocks, b)
			}
			for j := len(b.Transactions) - 1; j >= 0 && len(recentTxs) < 20; j-- {
				tx := b.Transactions[j]
				recentTxs = append(recentTxs, map[string]interface{}{
					"id":          tx.ID,
					"from":        tx.From,
					"to":          tx.To,
					"amount":      tx.Amount,
					"fee":         tx.Fee,
					"timestamp":   tx.Timestamp,
					"block_index": b.Index,
				})
			}
		}
		stateMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"stats":        stats,
			"blocks":       recentBlocks,
			"transactions": recentTxs,
		})
	})

	mux.HandleFunc("/explorer/search", func(w http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			http.Error(w, "Parâmetro de busca obrigatório", http.StatusBadRequest)
			return
		}

		stateMu.Lock()
		defer stateMu.Unlock()

		qUpper := strings.ToUpper(q)

		if strings.HasPrefix(qUpper, "ECO_") {
			for addr, wallet := range state.Wallets {
				if strings.EqualFold(addr, q) && wallet != nil {
					walletTxs := make([]map[string]interface{}, 0)
					minedBlocks := 0
					for i := len(state.Blockchain) - 1; i >= 0; i-- {
						b := state.Blockchain[i]
						if strings.EqualFold(b.Miner, addr) {
							minedBlocks++
						}
						for _, tx := range b.Transactions {
							if strings.EqualFold(tx.From, addr) || strings.EqualFold(tx.To, addr) {
								if len(walletTxs) < 15 {
									walletTxs = append(walletTxs, map[string]interface{}{
										"id":          tx.ID,
										"from":        tx.From,
										"to":          tx.To,
										"amount":      tx.Amount,
										"fee":         tx.Fee,
										"timestamp":   tx.Timestamp,
										"block_index": b.Index,
									})
								}
							}
						}
					}
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]interface{}{
						"type": "wallet",
						"data": map[string]interface{}{
							"address":       wallet.Address,
							"balance":       wallet.Balance,
							"balance_units": strconv.FormatUint(wallet.Balance.Units(), 10),
							"pending":       wallet.Pending,
							"is_admin":      wallet.Address == ADMIN_WALLET_ADDR,
							"mined_blocks":  minedBlocks,
							"tx_count":      len(walletTxs),
							"transactions":  walletTxs,
						},
					})
					return
				}
			}
			http.Error(w, "Carteira não encontrada", http.StatusNotFound)
			return
		}

		if strings.HasPrefix(qUpper, "TX_") {
			for i := len(state.Blockchain) - 1; i >= 0; i-- {
				b := state.Blockchain[i]
				for _, tx := range b.Transactions {
					if strings.EqualFold(tx.ID, q) {
						w.Header().Set("Content-Type", "application/json")
						json.NewEncoder(w).Encode(map[string]interface{}{
							"type": "transaction",
							"data": map[string]interface{}{
								"id":          tx.ID,
								"from":        tx.From,
								"to":          tx.To,
								"amount":      tx.Amount,
								"fee":         tx.Fee,
								"timestamp":   tx.Timestamp,
								"block_index": b.Index,
								"block_hash":  b.Hash,
							},
						})
						return
					}
				}
			}
			http.Error(w, "Transação não encontrada", http.StatusNotFound)
			return
		}

		if idx, err := strconv.Atoi(strings.TrimPrefix(q, "#")); err == nil {
			if idx >= 0 && idx < len(state.Blockchain) {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]interface{}{
					"type": "block",
					"data": state.Blockchain[idx],
				})
				return
			}
		}
		for i := len(state.Blockchain) - 1; i >= 0; i-- {
			b := state.Blockchain[i]
			if strings.HasPrefix(strings.ToLower(b.Hash), strings.ToLower(q)) && len(q) >= 6 {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]interface{}{
					"type": "block",
					"data": b,
				})
				return
			}
		}

		http.Error(w, "Nenhum resultado encontrado para a busca", http.StatusNotFound)
	})

	// Backup/restauração do banco — SOMENTE admin (X-Admin-Key).
	// GET /admin/backup: baixa o banco atual (para guardar fora da Railway
	// e para a primeira troca para o volume persistente).
	mux.HandleFunc("/admin/backup", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
			return
		}
		if !isAdminRequest(r) {
			http.Error(w, "Não autorizado", http.StatusUnauthorized)
			return
		}
		stateMu.Lock()
		saveState()
		data, err := json.MarshalIndent(state, "", "  ")
		stateMu.Unlock()
		if err != nil {
			http.Error(w, "Erro ao gerar backup", http.StatusInternalServerError)
			return
		}
		writeBackup(data, true)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", "attachment; filename=blockchain-backup.json")
		w.Write(data)
	})

	// POST /admin/restore: substitui o estado pelo backup enviado (admin).
	// Uso principal: primeira troca para o volume — baixar o backup do
	// servidor antigo e restaurar no novo, sem perder saldos. O estado
	// atual é copiado para backups/ antes de ser substituído.
	mux.HandleFunc("/admin/restore", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Método não permitido", http.StatusMethodNotAllowed)
			return
		}
		if !isAdminRequest(r) {
			http.Error(w, "Não autorizado", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024*1024)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Erro ao ler backup", http.StatusBadRequest)
			return
		}
		var restored AppState
		if err := json.Unmarshal(data, &restored); err != nil || restored.Wallets == nil {
			http.Error(w, "Backup inválido", http.StatusBadRequest)
			return
		}
		stateMu.Lock()
		if current, err := json.MarshalIndent(state, "", "  "); err == nil {
			writeBackup(current, true)
		}
		state = restored
		enforceTokenomicsCap()
		saveState()
		wallets := len(state.Wallets)
		blocks := len(state.Blockchain)
		stateMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "Backup restaurado", "wallets": wallets, "blocks": blocks,
		})
	})

	mux.HandleFunc("/download-launcher", func(w http.ResponseWriter, r *http.Request) {
		osParam := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("os")))

		// Minerador CLI simples (janela preta do CMD, arquivo .bat):
		// caminho principal de mineração. O pacote vai embutido no
		// binário do servidor (go:embed), porque a imagem final da
		// Railway não leva as pastas do repositório. Sem executável
		// válido embutido, responde 404: nunca entregar o launcher
		// antigo no lugar.
		if osParam == "windows-cli" || osParam == "cli" {
			serveMineradorCLI(w)
			return
		}
		if osParam == "windows-node" || osParam == "node" {
			serveNodePackage(w)
			return
		}

		zipName := "ecopacto-minerador.zip"
		zipPath := "./web/ecopacto-minerador.zip"

		switch osParam {
		case "linux":
			zipName = "ecopacto-miner-linux.zip"
			zipPath = "./web/ecopacto-miner-linux.zip"
		case "macos-intel", "darwin-amd64":
			zipName = "ecopacto-miner-macos-intel.zip"
			zipPath = "./web/ecopacto-miner-macos-intel.zip"
		case "macos-arm64", "darwin-arm64", "macos":
			zipName = "ecopacto-miner-macos-arm64.zip"
			zipPath = "./web/ecopacto-miner-macos-arm64.zip"
		}

		if data, err := os.ReadFile(zipPath); err == nil {
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", "attachment; filename="+zipName)
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Write(data)
			return
		}

		if osParam != "" && osParam != "windows" {
			http.Error(w, "Pacote para este sistema operacional não encontrado no servidor", http.StatusNotFound)
			return
		}

		exePath := "./ecopacto-launcher.exe"
		file, err := os.Open(exePath)
		if err != nil {
			http.Error(w, "Launcher não encontrado no servidor", http.StatusNotFound)
			return
		}
		defer file.Close()

		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		header := &zip.FileHeader{
			Name:     "bin/ecopacto-launcher.exe",
			Method:   zip.Deflate,
			Modified: time.Now(),
		}
		f, err := zw.CreateHeader(header)
		if err != nil {
			http.Error(w, "Erro ao gerar pacote ZIP", http.StatusInternalServerError)
			return
		}
		if _, err := io.Copy(f, file); err != nil {
			http.Error(w, "Erro ao copiar launcher", http.StatusInternalServerError)
			return
		}
		zw.Close()

		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", "attachment; filename=ecopacto-minerador.zip")
		w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
		w.Write(buf.Bytes())
	})

	// Limites por IP nas rotas públicas pesadas (além dos limites
	// específicos de login pelas palavras/cadastro/mineração).
	// Generosos para o uso normal da página e do node; barram abuso.
	routeLimits := map[string][2]int64{
		"/login":               {60, 900},
		"/recovery/link":       {30, 900},
		"/recovery/create":     {30, 900},
		"/recovery/regenerate": {30, 900},
		"/recovery/confirm":    {60, 900},
		"/auth/device-token":   {60, 900},
		"/auth/session":        {300, 60},
		"/profile":             {60, 60},
		"/wallet":              {600, 60},
		"/tokenomics":          {600, 60},
		"/network":             {600, 60},
		"/mine/work":           {600, 60},
		"/history":             {60, 60},
		"/explorer/recent":     {300, 60},
		"/explorer/search":     {300, 60},
		"/node/peers":          {300, 60},
		"/node/tx-pubkey":      {300, 60},
		"/download-node":       {60, 60},
		"/download-launcher":   {60, 60},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if lim, ok := routeLimits[r.URL.Path]; ok && r.Method != http.MethodOptions {
			if !rateLimitOK(r, r.URL.Path, int(lim[0]), lim[1]) {
				http.Error(w, "Muitas requisições. Aguarde um pouco.", http.StatusTooManyRequests)
				return
			}
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Admin-Key")
		w.Header().Set("Access-Control-Expose-Headers", "Content-Disposition, Content-Length")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method == http.MethodOptions {
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func main() {
	loadState()
	go midnightPayoutTask()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	fmt.Printf("🚀 ECOPACTO ONLINE NA PORTA %s (MaxSupply: %s ECO, banco: %s)\n", port, MAX_SUPPLY.String(), dbPath())
	if err := http.ListenAndServe("0.0.0.0:"+port, setupRouter()); err != nil {
		fmt.Printf("❌ Erro ao iniciar servidor: %v\n", err)
	}
}
