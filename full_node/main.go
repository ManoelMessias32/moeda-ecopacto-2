// EcoPacto Full Node (fase 2) — programa simples de janela preta.
//
// O que ele faz: baixa a cadeia de blocos do servidor semente (Railway)
// e de outros nodes, guarda uma cópia própria no PC (ecopacto-chain.json)
// e VALIDA sozinho cada bloco: encadeamento, prova de trabalho,
// dificuldade, janela de tempo, recompensa (50 ECO, halving a cada
// 3 anos) e teto de 30 bilhões. Bloco fora da regra é recusado, mesmo
// vindo do semente. Ele anuncia presença, troca altura com pares,
// pede os blocos que faltam e repassa bloco novo válido.
//
// O que ele ainda NÃO faz (honesto): saldos e transferências continuam
// coordenados pelo servidor central nesta fase. O node valida e guarda
// a cadeia e espalha blocos; consenso completo só com nodes suficientes.
// Rede em mainnet beta, sem promessa de retorno.
//
// Segurança: o node NUNCA pede 12 palavras, senha ou chave. O config
// não tem segredo nenhum.
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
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
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultSeed   = "https://ecopacto-api-production.up.railway.app"
	defaultListen = "127.0.0.1:8090"
	chainFileName = "ecopacto-chain.json"

	ecoScale        = uint64(100000) // 1 ECO = 100000 unidades (5 casas)
	maxSupplyUnits  = uint64(30000000000) * ecoScale
	initialReward   = uint64(50) * ecoScale
	legacyReward    = uint64(10) * ecoScale // blocos 1..4, antes da nova emissão
	legacyLastBlock = 4
	halvingInterval = int64(3 * 365 * 24 * 3600)
	minDifficulty   = uint64(500000)
	maxDifficulty   = uint64(100000000000)
	minBlockWaitSec = int64(540) // espera mínima de 9 min (bloco alvo 10 min)
	targetSolveSec  = int64(60)

	// Gênese e checkpoint REAIS da EcoPacto, fixos no programa: cadeia
	// de outra rede (outro começo) é recusada na porta, mesmo vindo
	// de par. O checkpoint é o bloco #183 conferido no servidor em
	// 2026-12-21; bloco de transferência sem assinatura só é aceito
	// de par até esse ponto do histórico antigo.
	realGenesisHash    = "303415bc6db427799b00e2cda8e54b7662b45f74de173e96d8d2f2bcd371ef96"
	realCheckpointIdx  = 183
	realCheckpointHash = "00000089005cae02f1cd7e0661e440fce6bca3707b885b4878ee0962e25fc762"
	maxTxPerBlock      = 100
	maxBlocksPerBatch  = 500
)

// Variáveis (não constantes) só para os testes usarem cadeia simulada.
var (
	pinnedGenesisHash = realGenesisHash
	checkpointIndex   = realCheckpointIdx
	checkpointHash    = realCheckpointHash
)

// EcoAmount em unidades mínimas, JSON como decimal exato em ECO.
type EcoAmount uint64

func (a EcoAmount) MarshalJSON() ([]byte, error) {
	whole := uint64(a) / ecoScale
	frac := uint64(a) % ecoScale
	if frac == 0 {
		return []byte(strconv.FormatUint(whole, 10)), nil
	}
	fracStr := strings.TrimRight(fmt.Sprintf("%05d", frac), "0")
	return []byte(fmt.Sprintf("%d.%s", whole, fracStr)), nil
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
	text = strings.Replace(text, ",", ".", 1)
	parts := strings.Split(text, ".")
	if len(parts) > 2 || parts[0] == "" || strings.HasPrefix(text, "-") {
		return fmt.Errorf("valor inválido")
	}
	fracStr := ""
	if len(parts) == 2 {
		fracStr = parts[1]
	}
	if len(fracStr) > 5 {
		return fmt.Errorf("valor com mais de 5 casas")
	}
	whole, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil || whole > 400000000000 {
		return fmt.Errorf("valor inválido")
	}
	var frac uint64
	if fracStr != "" {
		frac, err = strconv.ParseUint(fracStr+strings.Repeat("0", 5-len(fracStr)), 10, 64)
		if err != nil {
			return fmt.Errorf("valor inválido")
		}
	}
	*a = EcoAmount(whole*ecoScale + frac)
	return nil
}

func formatECO(units uint64) string {
	whole := units / ecoScale
	frac := units % ecoScale
	s := strconv.FormatUint(whole, 10)
	// separador de milhar pt-BR
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, '.')
		}
		out = append(out, c)
	}
	if frac == 0 {
		return string(out)
	}
	return fmt.Sprintf("%s,%05d", out, frac)
}

type Transaction struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Amount    EcoAmount `json:"amount"`
	Fee       EcoAmount `json:"fee"`
	Timestamp int64     `json:"timestamp"`
	// Mesmos campos do servidor, na mesma ordem: o hash do bloco de
	// transferência é calculado sobre o JSON das transações.
	IsP2P       bool    `json:"is_p2p,omitempty"`
	P2PTotalUSD float64 `json:"p2p_total_usd,omitempty"`
	PricePerECO float64 `json:"price_per_eco,omitempty"`
}

type Block struct {
	Index         int           `json:"index"`
	Timestamp     int64         `json:"timestamp"`
	WorkTimestamp int64         `json:"work_timestamp,omitempty"`
	Transactions  []Transaction `json:"transactions"`
	PrevHash      string        `json:"prev_hash"`
	Hash          string        `json:"hash"`
	Nonce         uint64        `json:"nonce"`
	Miner         string        `json:"miner"`
	Difficulty    uint64        `json:"difficulty"`
	Reward        EcoAmount     `json:"reward"`
	// Assinatura Ed25519 do servidor central (bloco NETWORK_TX novo).
	Signature string `json:"signature,omitempty"`
}

type config struct {
	Seed      string   `json:"seed"`
	Listen    string   `json:"listen"`
	Peers     []string `json:"peers"`
	PublicURL string   `json:"public_url"`
}

type chainStore struct {
	NodeID string  `json:"node_id"`
	Blocks []Block `json:"blocks"`
	// Identidade do node (assina o anúncio de par) e chave PÚBLICA
	// que assina bloco de transferência no servidor central.
	// A chave privada do node fica só neste arquivo, no PC da pessoa.
	NodePrivateKey string `json:"node_private_key,omitempty"`
	TxPublicKey    string `json:"tx_public_key,omitempty"`
}

type peerInfo struct {
	NodeID      string `json:"node_id"`
	Height      int    `json:"height"`
	LatestBlock int    `json:"latest_block"`
	TipHash     string `json:"tip_hash"`
	PublicURL   string `json:"public_url,omitempty"`
	LastSeen    int64  `json:"last_seen"`
	PublicKey   string `json:"public_key,omitempty"`
	Timestamp   int64  `json:"timestamp,omitempty"`
	Signature   string `json:"signature,omitempty"`
}

type node struct {
	cfg    config
	client *http.Client
	dir    string

	privKey  ed25519.PrivateKey
	txPubKey ed25519.PublicKey

	mu     sync.Mutex
	blocks []Block
	supply uint64 // soma das recompensas validadas, em unidades
	nodeID string
	peers  map[string]peerInfo // por node_id ou URL
	seedOK bool
}

// ---------- validação da cadeia (o coração do full node) ----------

func workHash(index int, prevHash, miner string, timestamp int64, nonce uint64) (string, uint64) {
	record := fmt.Sprintf("%d:%s:%s:%d:%d", index, prevHash, miner, timestamp, nonce)
	sum := sha256.Sum256([]byte(record))
	return hex.EncodeToString(sum[:]), binary.BigEndian.Uint64(sum[:8])
}

func genesisHash(b Block) string {
	txData, _ := json.Marshal(b.Transactions)
	record := fmt.Sprintf("%d%d%s%s%d%s", b.Index, b.Timestamp, string(txData), b.PrevHash, b.Nonce, b.Miner)
	sum := sha256.Sum256([]byte(record))
	return hex.EncodeToString(sum[:])
}

func targetFor(difficulty uint64, index int) uint64 {
	if difficulty < minDifficulty {
		difficulty = minDifficulty
	}
	// Era antiga (blocos 1..4, recompensa 10 ECO, bloco de 1 minuto):
	// o alvo era dificuldade/1000. Da nova emissão em diante: /10.
	divisor := uint64(10)
	if index <= legacyLastBlock {
		divisor = 1000
	}
	expected := difficulty / divisor
	if expected < 100 {
		expected = 100
	}
	return math.MaxUint64 / expected
}

// recompensaEsperada devolve a recompensa da regra para o bloco, em unidades.
func recompensaEsperada(index int, blockTs, genesisTs int64) uint64 {
	if index == 0 {
		return 0
	}
	if index <= legacyLastBlock {
		return legacyReward
	}
	elapsed := blockTs - genesisTs
	if elapsed < 0 {
		elapsed = 0
	}
	halvings := uint(elapsed / halvingInterval)
	if halvings >= 4 {
		return 0
	}
	return initialReward >> halvings
}

// dificuldadeEsperada confere a transição de dificuldade da era nova:
// ajuste proporcional ao tempo de resolução, passo entre 1/4 e 4x.
func dificuldadeEsperada(prev Block, blockTs, lastMinedTs int64) uint64 {
	oldDiff := prev.Difficulty
	if oldDiff < minDifficulty {
		oldDiff = 4582120 // BASE_DIFFICULTY do servidor
	}
	if lastMinedTs <= 0 {
		lastMinedTs = prev.Timestamp
	}
	solveSec := blockTs - (lastMinedTs + minBlockWaitSec)
	if solveSec < 1 {
		solveSec = 1
	}
	scaled := float64(oldDiff) * float64(targetSolveSec) / float64(solveSec)
	if scaled < float64(oldDiff)/4 {
		scaled = float64(oldDiff) / 4
	}
	if scaled > float64(oldDiff)*4 {
		scaled = float64(oldDiff) * 4
	}
	newDiff := uint64(scaled)
	if newDiff < minDifficulty {
		newDiff = minDifficulty
	}
	if newDiff > maxDifficulty {
		newDiff = maxDifficulty
	}
	return newDiff
}

// validateBlock confere UM bloco contra o anterior. supplyBefore é a
// soma das recompensas já validadas. Erro em português simples.
// txBlockSigningPayload é o texto assinado pelo servidor central
// em bloco de transferência (mesmo formato do servidor).
func txBlockSigningPayload(b Block) []byte {
	txData, _ := json.Marshal(b.Transactions)
	return []byte(fmt.Sprintf("ecopacto-tx-block-v1|%d|%d|%s|%s|%s",
		b.Index, b.Timestamp, b.PrevHash, b.Hash, string(txData)))
}

// validateBlock confere UM bloco. txPubKey é a chave pública do
// servidor central; allowUnsignedTx só vale para bloco vindo direto
// do semente (HTTPS) ou da cópia local já guardada — bloco de
// transferência vindo de PAR depois do checkpoint precisa de
// assinatura válida, senão qualquer par envenenaria a cópia local
// com transferência falsa.
func validateBlock(prev *Block, b Block, genesisTs int64, supplyBefore uint64, nowUnix, lastMinedTs int64, txPubKey ed25519.PublicKey, allowUnsignedTx bool) error {
	if b.Index == 0 {
		if prev != nil {
			return fmt.Errorf("bloco gênese fora do lugar")
		}
		if b.PrevHash != "0" || b.Miner != "GENESIS" || uint64(b.Reward) != 0 {
			return fmt.Errorf("bloco gênese fora da regra")
		}
		if !strings.EqualFold(b.Hash, genesisHash(b)) {
			return fmt.Errorf("hash do bloco gênese não confere")
		}
		if pinnedGenesisHash != "" && !strings.EqualFold(b.Hash, pinnedGenesisHash) {
			return fmt.Errorf("bloco gênese de outra rede recusado (não é o gênese da EcoPacto)")
		}
		return nil
	}
	if prev == nil {
		return fmt.Errorf("falta o bloco anterior")
	}
	if b.Index != prev.Index+1 {
		return fmt.Errorf("número do bloco fora de ordem (veio #%d, esperado #%d)", b.Index, prev.Index+1)
	}
	if !strings.EqualFold(b.PrevHash, prev.Hash) {
		return fmt.Errorf("bloco #%d não encadeia no anterior (hash anterior diferente)", b.Index)
	}
	if b.Miner == "" || b.Miner == "GENESIS" {
		return fmt.Errorf("bloco #%d sem minerador", b.Index)
	}
	if b.Timestamp < prev.Timestamp {
		return fmt.Errorf("bloco #%d com horário anterior ao bloco anterior", b.Index)
	}
	if b.Timestamp > nowUnix+3600 {
		return fmt.Errorf("bloco #%d com horário muito no futuro", b.Index)
	}
	// Bloco de transferência do servidor central: recompensa zero, sem
	// prova de trabalho, hash do conteúdo E assinatura do servidor
	// (depois do checkpoint, vindo de par). O node confere o hash, a
	// recompensa zero, as transações (valor e taxa de 2%) e a assinatura.
	if b.Miner == "NETWORK_TX" {
		if uint64(b.Reward) != 0 {
			return fmt.Errorf("bloco #%d de transferência com recompensa fora da regra (tem que ser zero)", b.Index)
		}
		if !strings.EqualFold(b.Hash, genesisHash(b)) {
			return fmt.Errorf("bloco #%d de transferência: hash não confere com o conteúdo", b.Index)
		}
		if len(b.Transactions) == 0 || len(b.Transactions) > maxTxPerBlock {
			return fmt.Errorf("bloco #%d de transferência com quantidade de transações fora da regra", b.Index)
		}
		for _, tx := range b.Transactions {
			if tx.Amount == 0 || uint64(tx.Amount) > maxSupplyUnits || tx.From == "" || tx.To == "" || tx.From == tx.To {
				return fmt.Errorf("bloco #%d com transação inválida", b.Index)
			}
			if uint64(tx.Fee) != uint64(tx.Amount)*2/100 {
				return fmt.Errorf("bloco #%d com taxa de transação fora da regra de 2%%", b.Index)
			}
		}
		if b.Signature != "" {
			sig, err := hex.DecodeString(b.Signature)
			if err != nil || len(txPubKey) != ed25519.PublicKeySize ||
				!ed25519.Verify(txPubKey, txBlockSigningPayload(b), sig) {
				return fmt.Errorf("bloco #%d de transferência com assinatura inválida recusado", b.Index)
			}
		} else if !allowUnsignedTx && b.Index > checkpointIndex {
			return fmt.Errorf("bloco #%d de transferência sem assinatura do servidor recusado", b.Index)
		}
		return nil
	}
	// Janela de tempo: depois do anterior, respeitando a espera mínima
	// da era, e não muito no futuro (tolerância de relógio de 1 hora).
	// A espera mínima conta do último bloco MINERADO (bloco de
	// transferência no meio não reinicia a espera).
	gapFrom := prev.Timestamp
	if lastMinedTs > 0 {
		gapFrom = lastMinedTs
	}
	gap := b.Timestamp - gapFrom
	minGap := minBlockWaitSec
	if b.Index <= legacyLastBlock {
		minGap = 50 // era do bloco de 1 minuto
	}
	if gap < minGap {
		return fmt.Errorf("bloco #%d chegou cedo demais (%ds depois do último minerado)", b.Index, gap)
	}
	// Recompensa exatamente a da regra: nem um pouquinho a mais.
	want := recompensaEsperada(b.Index, b.Timestamp, genesisTs)
	if uint64(b.Reward) != want {
		return fmt.Errorf("bloco #%d com recompensa fora da regra (%s ECO, esperado %s ECO)",
			b.Index, formatECO(uint64(b.Reward)), formatECO(want))
	}
	if supplyBefore+want > maxSupplyUnits {
		return fmt.Errorf("bloco #%d passaria do teto de 30 bilhões de ECO", b.Index)
	}
	// Dificuldade: na era nova a transição é determinística e conferida;
	// na era antiga, pelo menos dentro dos limites.
	if b.Difficulty < minDifficulty || b.Difficulty > maxDifficulty {
		return fmt.Errorf("bloco #%d com dificuldade fora dos limites", b.Index)
	}
	if b.Index > legacyLastBlock {
		if wantDiff := dificuldadeEsperada(*prev, b.Timestamp, lastMinedTs); b.Difficulty != wantDiff {
			return fmt.Errorf("bloco #%d com dificuldade fora da regra de ajuste", b.Index)
		}
	}
	// Prova de trabalho: o hash tem que ser o do trabalho E ficar
	// abaixo do alvo da dificuldade vigente (a gravada no bloco anterior).
	workTs := b.WorkTimestamp
	if workTs == 0 {
		// Blocos antigos não gravavam o horário do trabalho: ele é o
		// início da mineração, um pouco antes do horário de chegada.
		// Procuramos para trás (até 6h) o horário que reproduz o hash.
		workTs = -1
		for back := int64(0); back <= 6*3600; back++ {
			h, _ := workHash(b.Index, b.PrevHash, b.Miner, b.Timestamp-back, b.Nonce)
			if strings.EqualFold(h, b.Hash) {
				workTs = b.Timestamp - back
				break
			}
		}
		if workTs < 0 {
			return fmt.Errorf("bloco #%d: hash não confere com o trabalho (nonce/horário)", b.Index)
		}
	} else {
		h, _ := workHash(b.Index, b.PrevHash, b.Miner, workTs, b.Nonce)
		if !strings.EqualFold(h, b.Hash) {
			return fmt.Errorf("bloco #%d: hash não confere com o trabalho (nonce/horário)", b.Index)
		}
	}
	_, prefix := workHash(b.Index, b.PrevHash, b.Miner, workTs, b.Nonce)
	if prefix > targetFor(prev.Difficulty, b.Index) {
		return fmt.Errorf("bloco #%d sem prova de trabalho suficiente para a dificuldade", b.Index)
	}
	// Transações dentro do bloco (hoje os blocos vão vazios; se um dia
	// levarem transferências, valor e taxa precisam fazer sentido).
	if len(b.Transactions) > maxTxPerBlock {
		return fmt.Errorf("bloco #%d com transações demais", b.Index)
	}
	for _, tx := range b.Transactions {
		if tx.Amount == 0 || uint64(tx.Amount) > maxSupplyUnits || tx.From == "" || tx.To == "" || tx.From == tx.To {
			return fmt.Errorf("bloco #%d com transação inválida", b.Index)
		}
		wantFee := uint64(tx.Amount) * 2 / 100
		if uint64(tx.Fee) != wantFee {
			return fmt.Errorf("bloco #%d com taxa de transação fora da regra de 2%%", b.Index)
		}
	}
	return nil
}

// validateChain confere a cadeia inteira e devolve a oferta minerada.
func validateChain(blocks []Block, nowUnix int64, txPubKey ed25519.PublicKey, allowUnsignedTx bool) (uint64, error) {
	if len(blocks) == 0 {
		return 0, fmt.Errorf("cadeia vazia")
	}
	genesisTs := blocks[0].Timestamp
	var supply uint64
	var prev *Block
	var lastMinedTs int64
	for i := range blocks {
		if err := validateBlock(prev, blocks[i], genesisTs, supply, nowUnix, lastMinedTs, txPubKey, allowUnsignedTx); err != nil {
			return 0, err
		}
		if checkpointHash != "" && blocks[i].Index == checkpointIndex &&
			!strings.EqualFold(blocks[i].Hash, checkpointHash) {
			return 0, fmt.Errorf("cadeia não passa pelo checkpoint do bloco #%d da EcoPacto; recusada", checkpointIndex)
		}
		supply += uint64(blocks[i].Reward)
		if blocks[i].Index > 0 && blocks[i].Miner != "NETWORK_TX" {
			lastMinedTs = blocks[i].Timestamp
		}
		prev = &blocks[i]
	}
	return supply, nil
}

// ---------- estado local ----------

func (n *node) height() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.blocks)
}

func (n *node) tip() (int, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.blocks) == 0 {
		return 0, "0"
	}
	last := n.blocks[len(n.blocks)-1]
	return last.Index, last.Hash
}

func (n *node) saveLocked() error {
	store := chainStore{NodeID: n.nodeID, Blocks: n.blocks}
	if len(n.privKey) == ed25519.PrivateKeySize {
		store.NodePrivateKey = hex.EncodeToString(n.privKey)
	}
	if len(n.txPubKey) == ed25519.PublicKeySize {
		store.TxPublicKey = hex.EncodeToString(n.txPubKey)
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(n.dir, chainFileName+".tmp")
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(n.dir, chainFileName))
}

func (n *node) load() error {
	path := filepath.Join(n.dir, chainFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // primeira vez: sincroniza do zero
		}
		return err
	}
	var store chainStore
	if err := json.Unmarshal(data, &store); err != nil {
		return fmt.Errorf("arquivo %s com erro de leitura: %v", chainFileName, err)
	}
	n.nodeID = store.NodeID
	if raw, err := hex.DecodeString(store.NodePrivateKey); err == nil && len(raw) == ed25519.PrivateKeySize {
		n.privKey = ed25519.PrivateKey(raw)
	}
	if raw, err := hex.DecodeString(store.TxPublicKey); err == nil && len(raw) == ed25519.PublicKeySize {
		n.txPubKey = ed25519.PublicKey(raw)
	}
	if len(store.Blocks) > 0 {
		// Cópia local já guardada: aceita transferência antiga sem
		// assinatura (ela só entrou vindo do semente ou assinada).
		supply, err := validateChain(store.Blocks, time.Now().Unix(), n.txPubKey, true)
		if err != nil {
			return fmt.Errorf("a cópia local não passou na validação (%v). Apague o %s para baixar de novo", err, chainFileName)
		}
		n.blocks = store.Blocks
		n.supply = supply
	}
	return nil
}

func newNodeID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("NODE_%d", time.Now().Unix())
	}
	return "NODE_" + hex.EncodeToString(b)
}

// Identidade assinada do node: ID deriva da chave pública e o
// anúncio vai assinado. A chave privada fica só no arquivo local.
func nodeIDForPublicKey(pub []byte) string {
	sum := sha256.Sum256(pub)
	return "NODE_" + hex.EncodeToString(sum[:])[:16]
}

func (n *node) ensureIdentity() {
	if len(n.privKey) != ed25519.PrivateKeySize {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			if n.nodeID == "" {
				n.nodeID = newNodeID()
			}
			return
		}
		n.privKey = priv
	}
	n.nodeID = nodeIDForPublicKey(n.privKey.Public().(ed25519.PublicKey))
}

func nodeAnnouncePayload(p peerInfo) []byte {
	return []byte(fmt.Sprintf("ecopacto-node-announce-v1|%s|%d|%d|%s|%s|%d",
		p.NodeID, p.Height, p.LatestBlock, p.TipHash, p.PublicURL, p.Timestamp))
}

func verifyNodeAnnounce(p peerInfo) bool {
	pub, err := hex.DecodeString(p.PublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize || p.NodeID != nodeIDForPublicKey(pub) {
		return false
	}
	now := time.Now().Unix()
	if p.Timestamp < now-300 || p.Timestamp > now+300 {
		return false
	}
	sig, err := hex.DecodeString(p.Signature)
	return err == nil && len(sig) == ed25519.SignatureSize &&
		ed25519.Verify(ed25519.PublicKey(pub), nodeAnnouncePayload(p), sig)
}

// URL de par DESCOBERTO (veio de anúncio): só pública de verdade.
// Par do config.json é escolha da própria pessoa e não passa aqui.
func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return false
		}
		if ip4[0] == 0 || ip4[0] >= 240 {
			return false
		}
	}
	return true
}

func safeDiscoveredPeerURL(u string) bool {
	if u == "" || len(u) > 200 {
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
	if !strings.Contains(host, ".") {
		return false
	}
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return false
		}
	}
	return true
}

var errFork = fmt.Errorf("bifurcação")

// appendBlocks valida e acrescenta blocos novos. trusted=true só
// para bloco vindo direto do semente; de par, transferência depois
// do checkpoint precisa de assinatura. Devolve quantos entraram.
func (n *node) appendBlocks(incoming []Block, trusted bool) (int, error) {
	if len(incoming) > maxBlocksPerBatch {
		return 0, fmt.Errorf("lote de blocos grande demais recusado")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	added := 0
	for _, b := range incoming {
		if b.Index < len(n.blocks) {
			// Já temos: precisa ser o mesmo bloco, senão é bifurcação.
			if !strings.EqualFold(n.blocks[b.Index].Hash, b.Hash) {
				return added, fmt.Errorf("%w no bloco #%d: a cópia local e a recebida são diferentes", errFork, b.Index)
			}
			continue
		}
		var prev *Block
		genesisTs := b.Timestamp
		if len(n.blocks) > 0 {
			prev = &n.blocks[len(n.blocks)-1]
			genesisTs = n.blocks[0].Timestamp
		}
		var lastMinedTs int64
		for i := len(n.blocks) - 1; i >= 0; i-- {
			if n.blocks[i].Index > 0 && n.blocks[i].Miner != "NETWORK_TX" {
				lastMinedTs = n.blocks[i].Timestamp
				break
			}
		}
		if err := validateBlock(prev, b, genesisTs, n.supply, time.Now().Unix(), lastMinedTs, n.txPubKey, trusted); err != nil {
			return added, err
		}
		n.blocks = append(n.blocks, b)
		n.supply += uint64(b.Reward)
		added++
	}
	if added > 0 {
		if err := n.saveLocked(); err != nil {
			return added, fmt.Errorf("validou, mas não conseguiu gravar a cópia local: %v", err)
		}
	}
	return added, nil
}

// ---------- rede: semente e pares ----------

type blocksResponse struct {
	Blocks []Block `json:"blocks"`
	Height int     `json:"height"`
	Tip    string  `json:"tip_hash"`
}

func (n *node) fetchBlocks(base string, from int) (*blocksResponse, error) {
	url := fmt.Sprintf("%s/node/blocks?from=%d&limit=200", strings.TrimRight(base, "/"), from)
	resp, err := n.client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s respondeu %d", base, resp.StatusCode)
	}
	var out blocksResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// fetchTxPubKey busca no SEMPRE (semente, HTTPS) a chave pública
// que assina bloco de transferência e guarda na cópia local. Par
// nenhum consegue trocar essa chave: ela só vem do semente.
func (n *node) fetchTxPubKey() {
	resp, err := n.client.Get(strings.TrimRight(n.cfg.Seed, "/") + "/node/tx-pubkey")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	var out struct {
		PublicKey string `json:"public_key"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out) != nil {
		return
	}
	raw, err := hex.DecodeString(out.PublicKey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return
	}
	n.mu.Lock()
	changed := !bytes.Equal(n.txPubKey, raw)
	n.txPubKey = ed25519.PublicKey(raw)
	if changed {
		_ = n.saveLocked()
	}
	n.mu.Unlock()
}

// replaceChain troca a cópia local por uma cadeia candidata inteira
// já validada (regra de bifurcação: cadeia válida mais longa vence;
// vindo do semente, a dele vence mesmo empatada, pois é a referência
// desta fase). Cadeia com transferência falsa sem assinatura nunca
// valida, então nunca substitui a cópia boa.
func (n *node) replaceChain(candidate []Block, trusted bool) (bool, error) {
	supply, err := validateChain(candidate, time.Now().Unix(), n.txPubKey, trusted)
	if err != nil {
		return false, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(candidate) < len(n.blocks) || (len(candidate) == len(n.blocks) && !trusted) {
		return false, nil
	}
	if len(candidate) == len(n.blocks) && len(candidate) > 0 &&
		strings.EqualFold(candidate[len(candidate)-1].Hash, n.blocks[len(n.blocks)-1].Hash) {
		return false, nil
	}
	n.blocks = candidate
	n.supply = supply
	if err := n.saveLocked(); err != nil {
		return false, err
	}
	return true, nil
}

func (n *node) fetchFullChain(base string) ([]Block, error) {
	var all []Block
	for batch := 0; batch < 200; batch++ {
		res, err := n.fetchBlocks(base, len(all))
		if err != nil {
			return nil, err
		}
		if len(res.Blocks) == 0 {
			return all, nil
		}
		if len(res.Blocks) > maxBlocksPerBatch {
			return nil, fmt.Errorf("lote de blocos grande demais recusado")
		}
		all = append(all, res.Blocks...)
	}
	return nil, fmt.Errorf("cadeia grande demais para sincronizar de uma vez")
}

// syncFrom baixa de uma fonte (semente ou par) até alcançar a altura dela.
func (n *node) syncFrom(base string) (int, error) {
	trusted := strings.TrimRight(base, "/") == strings.TrimRight(n.cfg.Seed, "/")
	if trusted {
		n.fetchTxPubKey()
	}
	total := 0
	for batch := 0; batch < 200; batch++ {
		from := n.height()
		res, err := n.fetchBlocks(base, from)
		if err != nil {
			return total, err
		}
		if len(res.Blocks) == 0 {
			return total, nil
		}
		added, err := n.appendBlocks(res.Blocks, trusted)
		total += added
		if err != nil {
			if strings.Contains(err.Error(), errFork.Error()) {
				// Bifurcação: busca a cadeia inteira da fonte e só
				// troca se ela validar por completo e for mais longa
				// (ou vier do semente). Bloco falso não envenena.
				candidate, ferr := n.fetchFullChain(base)
				if ferr != nil {
					return total, err
				}
				replaced, rerr := n.replaceChain(candidate, trusted)
				if rerr != nil {
					return total, rerr
				}
				if replaced {
					return total + 1, nil
				}
			}
			return total, err
		}
		if added == 0 {
			return total, nil
		}
	}
	return total, fmt.Errorf("sincronização longa demais; continuo no próximo ciclo")
}

func (n *node) announce(base string) {
	n.ensureIdentity()
	idx, tip := n.tip()
	p := peerInfo{
		NodeID: n.nodeID, Height: n.height(), LatestBlock: idx,
		TipHash: tip, PublicURL: n.cfg.PublicURL, Timestamp: time.Now().Unix(),
	}
	if len(n.privKey) == ed25519.PrivateKeySize {
		p.PublicKey = hex.EncodeToString(n.privKey.Public().(ed25519.PublicKey))
		p.Signature = hex.EncodeToString(ed25519.Sign(n.privKey, nodeAnnouncePayload(p)))
	}
	payload, _ := json.Marshal(p)
	resp, err := n.client.Post(strings.TrimRight(base, "/")+"/node/announce",
		"application/json", bytes.NewReader(payload))
	if err == nil {
		resp.Body.Close()
	}
}

func (n *node) fetchPeers(base string) []peerInfo {
	resp, err := n.client.Get(strings.TrimRight(base, "/") + "/node/peers")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var out struct {
		Peers []peerInfo `json:"peers"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil {
		return nil
	}
	return out.Peers
}

// relayBlock repassa um bloco válido para pares alcançáveis e anuncia
// a nova altura no semente (quem não recebe direto busca depois).
func (n *node) relayBlock(b Block) {
	payload, _ := json.Marshal(map[string]interface{}{"block": b})
	n.mu.Lock()
	urls := []string{}
	for _, p := range n.peers {
		if p.PublicURL != "" && p.NodeID != n.nodeID && safeDiscoveredPeerURL(p.PublicURL) {
			urls = append(urls, p.PublicURL)
		}
	}
	n.mu.Unlock()
	for _, u := range urls {
		resp, err := n.client.Post(strings.TrimRight(u, "/")+"/node/block",
			"application/json", bytes.NewReader(payload))
		if err == nil {
			resp.Body.Close()
		}
	}
	n.announce(n.cfg.Seed)
}

// syncLoop mantém o node em dia: semente, pares do config e pares
// descobertos pelo semente. Sem abrir porta no roteador: tudo é
// conexão de saída; o semente faz a ponte de descoberta/altura.
func (n *node) syncLoop(logf func(string, ...interface{})) {
	semSemente := false
	for {
		added, err := n.syncFrom(n.cfg.Seed)
		n.mu.Lock()
		n.seedOK = err == nil
		n.mu.Unlock()
		if err != nil {
			// Avisa uma vez só; a linha viva de status mostra
			// "semente: sem contato agora" sem encher a tela.
			if !semSemente {
				logf("[AVISO] Sem contato com o servidor semente agora (%v). Continuo tentando; sua cópia local continua guardada.", err)
				semSemente = true
			}
		} else if added > 0 {
			semSemente = false
			idx, _ := n.tip()
			logf("[OK] Sincronizado: bloco #%d, %s ECO minerados na rede.", idx, formatECO(n.supplySnapshot()))
		} else {
			semSemente = false
		}
		n.announce(n.cfg.Seed)
		// Pares conhecidos: do config + descobertos no semente.
		seen := map[string]bool{}
		discovered := 0
		for _, p := range n.fetchPeers(n.cfg.Seed) {
			if discovered >= 20 {
				break
			}
			// Par descoberto precisa de anúncio assinado e URL pública
			// segura; senão o node nem guarda nem chama o endereço.
			if p.NodeID == n.nodeID || !verifyNodeAnnounce(p) {
				continue
			}
			discovered++
			n.mu.Lock()
			if len(n.peers) < 200 {
				n.peers[p.NodeID] = p
			}
			n.mu.Unlock()
			if p.PublicURL != "" && safeDiscoveredPeerURL(p.PublicURL) && !seen[p.PublicURL] {
				seen[p.PublicURL] = true
				if added, err := n.syncFrom(p.PublicURL); err == nil && added > 0 {
					logf("[OK] Recebi %d bloco(s) de um par e validei.", added)
				}
			}
		}
		for _, u := range n.cfg.Peers {
			if u != "" && !seen[u] {
				seen[u] = true
				if added, err := n.syncFrom(u); err == nil && added > 0 {
					logf("[OK] Recebi %d bloco(s) de um par do config e validei.", added)
				}
			}
		}
		time.Sleep(15 * time.Second)
	}
}

func (n *node) supplySnapshot() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.supply
}

func (n *node) peerCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	cutoff := time.Now().Unix() - 120
	count := 0
	for _, p := range n.peers {
		if p.LastSeen >= cutoff {
			count++
		}
	}
	return count
}

// ---------- servidor local do node (pares + minerador) ----------

func (n *node) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/node/status", func(w http.ResponseWriter, r *http.Request) {
		idx, tip := n.tip()
		writeJSON(w, map[string]interface{}{
			"node_id": n.nodeID, "height": n.height(), "latest_block": idx,
			"tip_hash": tip, "supply_eco": formatECO(n.supplySnapshot()),
			"supply_units": strconv.FormatUint(n.supplySnapshot(), 10),
			"peers":        n.peerCount(), "seed_ok": n.seedOK,
		})
	})

	mux.HandleFunc("/node/blocks", func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.Atoi(r.URL.Query().Get("from"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if from < 0 {
			from = 0
		}
		if limit <= 0 || limit > 500 {
			limit = 500
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		blocks := []Block{}
		if from < len(n.blocks) {
			end := from + limit
			if end > len(n.blocks) {
				end = len(n.blocks)
			}
			blocks = append(blocks, n.blocks[from:end]...)
		}
		tip := "0"
		if len(n.blocks) > 0 {
			tip = n.blocks[len(n.blocks)-1].Hash
		}
		writeJSON(w, blocksResponse{Blocks: blocks, Height: len(n.blocks), Tip: tip})
	})

	mux.HandleFunc("/node/peers", func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		peers := []peerInfo{}
		for _, p := range n.peers {
			peers = append(peers, p)
		}
		writeJSON(w, map[string]interface{}{"peers": peers})
	})

	mux.HandleFunc("/node/announce", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Use POST", http.StatusMethodNotAllowed)
			return
		}
		var p peerInfo
		if json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&p) != nil || p.NodeID == "" ||
			!verifyNodeAnnounce(p) || (p.PublicURL != "" && !safeDiscoveredPeerURL(p.PublicURL)) {
			http.Error(w, "Anúncio inválido", http.StatusBadRequest)
			return
		}
		p.LastSeen = time.Now().Unix()
		n.mu.Lock()
		if p.NodeID != n.nodeID && len(n.peers) < 200 {
			n.peers[p.NodeID] = p
		}
		n.mu.Unlock()
		writeJSON(w, map[string]interface{}{"ok": true, "height": n.height()})
	})

	// Recebe bloco de um par: valida sozinho; se entrar, repassa.
	mux.HandleFunc("/node/block", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Use POST", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Block Block `json:"block"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req) != nil {
			http.Error(w, "Bloco inválido", http.StatusBadRequest)
			return
		}
		added, err := n.appendBlocks([]Block{req.Block}, false)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]string{"error": "Bloco recusado: " + err.Error()})
			return
		}
		if added > 0 {
			tela.evento("[OK] Bloco #%d recebido de um par, validado e guardado. Oferta: %s ECO.",
				req.Block.Index, formatECO(n.supplySnapshot()))
			go n.relayBlock(req.Block)
		}
		writeJSON(w, map[string]interface{}{"ok": true, "height": n.height(), "added": added})
	})

	// Minerador apontando para o node local: trabalho e envio passam
	// por aqui; o bloco achado é validado pelo node e repassado.
	// Saldo continua no servidor central nesta fase (proxy ao semente).
	mux.HandleFunc("/mine/work", func(w http.ResponseWriter, r *http.Request) {
		n.proxy(w, r, "/mine/work?"+r.URL.RawQuery)
	})
	mux.HandleFunc("/mine/submit", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<10))
		status, data := n.proxyRaw(http.MethodPost, "/mine/submit", body)
		if status == http.StatusOK {
			// Busca o bloco novo, valida na cópia local e espalha.
			if _, err := n.syncFrom(n.cfg.Seed); err == nil {
				n.mu.Lock()
				var last *Block
				if len(n.blocks) > 0 {
					b := n.blocks[len(n.blocks)-1]
					last = &b
				}
				n.mu.Unlock()
				if last != nil {
					tela.evento("[OK] Bloco #%d minerado pelo seu minerador, validado pelo node e repassado. Oferta: %s ECO.",
						last.Index, formatECO(n.supplySnapshot()))
					go n.relayBlock(*last)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(data)
	})
	mux.HandleFunc("/network", func(w http.ResponseWriter, r *http.Request) {
		n.proxy(w, r, "/network")
	})
	mux.HandleFunc("/wallet", func(w http.ResponseWriter, r *http.Request) {
		n.proxy(w, r, "/wallet?"+r.URL.RawQuery)
	})

	return mux
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (n *node) proxyRaw(method, path string, body []byte) (int, []byte) {
	req, err := http.NewRequest(method, strings.TrimRight(n.cfg.Seed, "/")+path, bytes.NewReader(body))
	if err != nil {
		return http.StatusBadGateway, []byte(`{"error":"node sem contato com o servidor central"}`)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return http.StatusBadGateway, []byte(`{"error":"node sem contato com o servidor central"}`)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, data
}

func (n *node) proxy(w http.ResponseWriter, r *http.Request, path string) {
	status, data := n.proxyRaw(http.MethodGet, path, nil)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(data)
}

// ---------- programa ----------

func loadConfig(dir string) config {
	cfg := config{Seed: defaultSeed, Listen: defaultListen}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err == nil {
		_ = json.Unmarshal(data, &cfg)
	}
	if cfg.Seed == "" {
		cfg.Seed = defaultSeed
	}
	if cfg.Listen == "" {
		cfg.Listen = defaultListen
	}
	cfg.Seed = strings.TrimRight(cfg.Seed, "/")
	return cfg
}

// tela é a linha viva do node: status sempre na mesma linha e eventos
// (bloco novo, sincronizou, erro) como linhas definitivas.
var tela = novaTelaViva()

func main() {
	fmt.Println("==================================================")
	fmt.Println("   ECOPACTO - FULL NODE (ECO)")
	fmt.Println("==================================================")
	exe, _ := os.Executable()
	dir := "."
	if exe != "" {
		dir = filepath.Dir(exe)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.json")); err != nil {
		if _, err2 := os.Stat("config.json"); err2 == nil {
			dir = "."
		}
	}
	cfg := loadConfig(dir)
	n := &node{
		cfg: cfg, dir: dir,
		client: &http.Client{Timeout: 20 * time.Second},
		peers:  make(map[string]peerInfo),
	}
	if err := n.load(); err != nil {
		fmt.Println("[ERRO]", err)
		waitEnter()
		return
	}
	n.ensureIdentity()
	n.mu.Lock()
	_ = n.saveLocked()
	n.mu.Unlock()
	fmt.Println("[INFO] Node     :", n.nodeID)
	fmt.Println("[INFO] Semente  :", cfg.Seed)
	fmt.Printf("[INFO] Cópia local: %s (altura %d)\n", chainFileName, n.height())
	fmt.Println("[INFO] O node valida cada bloco sozinho e guarda a cadeia.")
	fmt.Println("[INFO] Ele NUNCA pede suas 12 palavras nem senha.")
	fmt.Println("[INFO] Saldos e transferências ainda são coordenados pelo")
	fmt.Println("       servidor central nesta fase (mainnet beta).")
	fmt.Println("[INFO] Para parar: aperte Ctrl+C ou feche esta janela.")
	fmt.Println("--------------------------------------------------")

	// Servidor local para pares e para o minerador (127.0.0.1 por padrão,
	// sem abrir porta no roteador). Se a porta estiver ocupada, tenta as
	// próximas e avisa qual abriu.
	listener, listenAddr := listenWithFallback(cfg.Listen)
	if listener != nil {
		fmt.Printf("[INFO] Ouvindo em http://%s (pares e minerador local)\n", listenAddr)
		fmt.Printf("[INFO] Minerador via node: no config.json do minerador, campo \"node\": \"http://%s\"\n", listenAddr)
		go http.Serve(listener, n.handler())
	} else {
		fmt.Println("[AVISO] Não consegui abrir a porta local; o node continua sincronizando e validando.")
	}

	// Primeira sincronização antes de entrar no ciclo.
	fmt.Println("[INFO] Sincronizando e validando os blocos...")
	if _, err := n.syncFrom(cfg.Seed); err != nil {
		fmt.Printf("[AVISO] Ainda não consegui sincronizar (%v). Vou continuar tentando.\n", err)
	} else {
		idx, _ := n.tip()
		fmt.Printf("[OK] Sincronizado e validado: bloco #%d, %s ECO minerados na rede.\n",
			idx, formatECO(n.supplySnapshot()))
	}
	n.announce(cfg.Seed)
	go n.statusLoop()
	n.syncLoop(func(format string, args ...interface{}) {
		tela.evento(format, args...)
	})
}

func (n *node) statusLoop() {
	// Linha viva atualizada no mesmo lugar, sem encher a tela.
	// Fora de terminal, a tela viva imprime no máximo 1 resumo/min.
	for {
		idx, _ := n.tip()
		n.mu.Lock()
		seedOK := n.seedOK
		n.mu.Unlock()
		tela.atualizar(linhaStatusNode(idx, formatECO(n.supplySnapshot()), n.peerCount(), seedOK))
		time.Sleep(5 * time.Second)
	}
}

func listenWithFallback(addr string) (net.Listener, string) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		host, portStr = "127.0.0.1", "8090"
	}
	port, _ := strconv.Atoi(portStr)
	if port == 0 {
		port = 8090
	}
	for i := 0; i < 10; i++ {
		candidate := net.JoinHostPort(host, strconv.Itoa(port+i))
		ln, err := net.Listen("tcp", candidate)
		if err == nil {
			return ln, candidate
		}
	}
	return nil, ""
}

func waitEnter() {
	fmt.Println("Aperte Enter para fechar.")
	var s string
	fmt.Scanln(&s)
}
