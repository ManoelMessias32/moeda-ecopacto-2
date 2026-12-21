// Minerador CLI da EcoPacto: janela preta do CMD, sem interface web.
// Lê config.json (wallet, threads, pool opcional), pede trabalho ao
// servidor, minera com SHA-256 e mostra tudo em português simples.
// Para parar: Ctrl+C ou fechar a janela.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultPool = "https://ecopacto-api-production.up.railway.app"

type config struct {
	Wallet string `json:"wallet"`
	Pool   string `json:"pool"`
	// Node (opcional): endereço do full node local, ex.:
	// "http://127.0.0.1:8090". Com ele, o minerador pede trabalho ao
	// node, que valida o bloco achado e repassa para a rede. Sem ele,
	// continua falando direto com o servidor, como antes.
	Node    string `json:"node"`
	Threads int    `json:"threads"`
}

type work struct {
	NextIndex     int     `json:"next_index"`
	LatestBlock   int     `json:"latest_block"`
	PrevHash      string  `json:"prev_hash"`
	Difficulty    uint64  `json:"difficulty"`
	TargetUint64  string  `json:"target_uint64"`
	RewardEco     float64 `json:"reward_eco"`
	RewardUnits   string  `json:"reward_units"`
	WaitSeconds   int64   `json:"wait_seconds"`
	BlockInterval int64   `json:"block_interval_seconds"`
	ServerTime    int64   `json:"server_time"`
	WalletExists  bool    `json:"wallet_exists"`
}

func stamp() string { return time.Now().Format("15:04:05") }

// ecoScale: 1 ECO = 100000 unidades mínimas (5 casas decimais).
const ecoScale = 100000

// formatEcoUnits formata unidades mínimas em pt-BR: milhar com ponto,
// fração com vírgula e 5 casas quando houver fração. Ex.: 24000000 -> "240",
// 189000 -> "1,89000", 123456789 -> "1.234,56789".
func formatEcoUnits(units uint64) string {
	whole := units / ecoScale
	frac := units % ecoScale
	s := strconv.FormatUint(whole, 10)
	// Separador de milhar.
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "." + s[i:]
	}
	if frac == 0 {
		return s
	}
	return fmt.Sprintf("%s,%05d", s, frac)
}

func parseUnits(s string) uint64 {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// session conta o que este CLI minerou desde que abriu.
type session struct {
	blocks int
	units  uint64
}

func (s *session) addBlock(rewardUnits uint64) {
	s.blocks++
	s.units += rewardUnits
}

type networkInfo struct {
	CirculatingSupplyUnits string `json:"circulating_supply_units"`
}

type walletInfo struct {
	Address      string `json:"address"`
	BalanceUnits string `json:"balance_units"`
}

// printStats mostra no CMD, sem precisar abrir a carteira: moedas já
// mineradas na rede, saldo da carteira do config e total da sessão.
// Consulta pública por endereço, sem login e sem segredo. Se alguma
// consulta falhar, avisa em português simples e a mineração continua.
func printStats(client *http.Client, cfg config, sess *session, tela *telaViva) {
	if resp, err := client.Get(cfg.Pool + "/network"); err == nil {
		var net networkInfo
		ok := resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&net) == nil && net.CirculatingSupplyUnits != ""
		resp.Body.Close()
		if ok {
			tela.evento("[INFO] Moedas ja mineradas na rede: %s ECO", formatEcoUnits(parseUnits(net.CirculatingSupplyUnits)))
		} else {
			tela.evento("[INFO] Nao consegui consultar as moedas mineradas na rede agora. Minerando continua.")
		}
	} else {
		tela.evento("[INFO] Nao consegui consultar as moedas mineradas na rede agora. Minerando continua.")
	}

	balanceOK := false
	if resp, err := client.Get(cfg.Pool + "/wallet?address=" + url.QueryEscape(cfg.Wallet)); err == nil {
		var wal *walletInfo
		if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&wal) == nil && wal != nil && wal.BalanceUnits != "" {
			tela.evento("[INFO] Saldo da sua carteira: %s ECO", formatEcoUnits(parseUnits(wal.BalanceUnits)))
			balanceOK = true
		}
		resp.Body.Close()
	}
	if !balanceOK {
		tela.evento("[INFO] Nao consegui consultar o saldo da carteira agora. Minerando continua.")
	}

	tela.evento("[INFO] Nesta sessao: %d bloco(s) encontrado(s), %s ECO minerados", sess.blocks, formatEcoUnits(sess.units))
}

func loadConfig() (config, error) {
	cfg := config{Pool: defaultPool, Threads: 2}
	// config.json ao lado do executável (ou na pasta atual).
	paths := []string{"config.json"}
	if exe, err := os.Executable(); err == nil {
		paths = []string{filepath.Join(filepath.Dir(exe), "config.json"), "config.json"}
	}
	var data []byte
	var err error
	for _, p := range paths {
		if data, err = os.ReadFile(p); err == nil {
			break
		}
	}
	if err != nil {
		return cfg, fmt.Errorf("nao achei o arquivo config.json. Ele precisa ficar na mesma pasta do minerador")
	}
	// Config antigo pode ter campo "port": ele é ignorado.
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("config.json com erro de escrita. Confira as aspas e virgulas, ou baixe um novo na pagina da carteira")
	}
	cfg.Wallet = strings.TrimSpace(cfg.Wallet)
	if cfg.Pool == "" {
		cfg.Pool = defaultPool
	}
	cfg.Pool = strings.TrimRight(cfg.Pool, "/")
	cfg.Node = strings.TrimRight(strings.TrimSpace(cfg.Node), "/")
	if cfg.Node != "" {
		cfg.Pool = cfg.Node
	}
	if cfg.Threads < 1 {
		cfg.Threads = 1
	}
	if cfg.Threads > 64 {
		cfg.Threads = 64
	}
	if cfg.Wallet == "" || strings.Contains(cfg.Wallet, "COLE_") || strings.Contains(cfg.Wallet, "COLOQUE") {
		return cfg, fmt.Errorf("falta o endereco da carteira no config.json. Abra o arquivo, cole seu endereco ECO_... no campo \"wallet\" e salve")
	}
	return cfg, nil
}

func fetchWork(client *http.Client, cfg config) (*work, error) {
	resp, err := client.Get(cfg.Pool + "/mine/work?address=" + url.QueryEscape(cfg.Wallet))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("servidor respondeu %d", resp.StatusCode)
	}
	var w work
	if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
		return nil, err
	}
	return &w, nil
}

func targetOf(w *work) uint64 {
	if w.TargetUint64 != "" {
		if v, err := strconv.ParseUint(w.TargetUint64, 10, 64); err == nil && v > 0 {
			return v
		}
	}
	diff := w.Difficulty
	if diff < 500000 {
		diff = 500000
	}
	expected := diff / 10
	if expected < 100 {
		expected = 100
	}
	return math.MaxUint64 / expected
}

// mine procura um nonce válido com N threads. Retorna hash e nonce.
func mine(cfg config, w *work, counter *atomic.Uint64) (string, uint64, int64, bool) {
	target := targetOf(w)
	ts := time.Now().Unix()
	if w.ServerTime > ts {
		ts = w.ServerTime
	}
	var found atomic.Bool
	var resultHash atomic.Value
	var resultNonce atomic.Uint64
	var wg sync.WaitGroup
	for t := 0; t < cfg.Threads; t++ {
		wg.Add(1)
		go func(start uint64) {
			defer wg.Done()
			nonce := start
			for !found.Load() {
				nonce += uint64(cfg.Threads)
				record := fmt.Sprintf("%d:%s:%s:%d:%d", w.NextIndex, w.PrevHash, cfg.Wallet, ts, nonce)
				sum := sha256.Sum256([]byte(record))
				counter.Add(1)
				if binary.BigEndian.Uint64(sum[:8]) <= target {
					if found.CompareAndSwap(false, true) {
						resultHash.Store(hex.EncodeToString(sum[:]))
						resultNonce.Store(nonce)
					}
					return
				}
			}
		}(uint64(t))
	}
	wg.Wait()
	if !found.Load() {
		return "", 0, ts, false
	}
	return resultHash.Load().(string), resultNonce.Load(), ts, true
}

func main() {
	fmt.Println("==================================================")
	fmt.Println("   ECOPACTO - MINERADOR CLI (ECO) (SHA-256)")
	fmt.Println("==================================================")
	cfg, err := loadConfig()
	if err != nil {
		fmt.Println("[ERRO]", err)
		fmt.Println("Corrija e abra o minerador.bat de novo.")
		waitEnter()
		return
	}
	fmt.Println("[INFO] Carteira :", cfg.Wallet)
	if cfg.Node != "" {
		fmt.Println("[INFO] Node local:", cfg.Node, "(o bloco achado e validado pelo node)")
	} else {
		fmt.Println("[INFO] Servidor :", cfg.Pool)
	}
	fmt.Printf("[INFO] Threads  : %d nucleos ativos\n", cfg.Threads)
	fmt.Println("[INFO] Bloco alvo a cada 10 minutos. Recompensa atual: 50 ECO.")
	fmt.Println("[INFO] Para parar: aperte Ctrl+C ou feche esta janela.")
	fmt.Println("--------------------------------------------------")

	client := &http.Client{Timeout: 15 * time.Second}
	tela := novaTelaViva()
	warnedWallet := false
	sess := &session{}
	lastStatsBlock := -1
	for {
		w, err := fetchWork(client, cfg)
		if err != nil {
			// Linha viva com contador, sem encher a tela se ficar sem internet.
			for restante := int64(10); restante > 0; restante-- {
				tela.atualizar(fmt.Sprintf("[%s] Sem conexao com o servidor. Confira sua internet. Tentando de novo em %s...", stamp(), formatContador(restante)))
				time.Sleep(time.Second)
			}
			continue
		}
		if !w.WalletExists {
			if !warnedWallet {
				tela.evento("[%s] Carteira ainda nao reconhecida na rede. Crie ou entre na carteira web pelas 12 palavras e confira o endereco no config.json.", stamp())
				warnedWallet = true
			}
			for restante := int64(10); restante > 0; restante-- {
				tela.atualizar(fmt.Sprintf("[%s] Aguardando a carteira ser reconhecida na rede: %s", stamp(), formatContador(restante)))
				time.Sleep(time.Second)
			}
			continue
		}
		warnedWallet = false
		reward := w.RewardEco
		if reward == 0 {
			reward = 50
		}
		tela.evento("[%s] Conectado a rede! Bloco atual: #%d (Recompensa: %g ECO)", stamp(), w.LatestBlock, reward)
		if w.LatestBlock != lastStatsBlock {
			printStats(client, cfg, sess, tela)
			lastStatsBlock = w.LatestBlock
		}
		if w.WaitSeconds > 0 {
			// Contador regressivo vivo numa linha so, sem encher a tela.
			prazo := time.Now().Add(time.Duration(w.WaitSeconds) * time.Second)
			for {
				restante := int64(time.Until(prazo).Seconds())
				if restante <= 0 {
					break
				}
				tela.atualizar(linhaAguardando(restante, w.LatestBlock))
				time.Sleep(time.Second)
			}
			tela.encerrar()
			continue
		}

		var counter atomic.Uint64
		start := time.Now()
		done := make(chan struct{})
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			// Velocidade dos ultimos 10 segundos (janela), nao a media
			// desde o comeco do bloco: assim trocar threads ou o PC
			// esquentar aparece na hora na tela. A linha e viva: se
			// atualiza no mesmo lugar, com contador de tempo e de
			// tentativas, sem encher a tela.
			type amostra struct {
				t     time.Time
				count uint64
			}
			amostras := []amostra{{start, 0}}
			mostrar := func(now time.Time) {
				atual := counter.Load()
				amostras = append(amostras, amostra{now, atual})
				for len(amostras) > 1 && now.Sub(amostras[0].t) > 10*time.Second {
					amostras = amostras[1:]
				}
				base := amostras[0]
				vel := velocidadeJanela(atual, base.count, now.Sub(base.t).Seconds())
				tela.atualizar(linhaMinerando(w.NextIndex, int64(now.Sub(start).Seconds()), vel, atual))
			}
			mostrar(start)
			for {
				select {
				case <-done:
					return
				case now := <-ticker.C:
					mostrar(now)
				}
			}
		}()
		hash, nonce, ts, ok := mine(cfg, w, &counter)
		close(done)
		<-finished
		tela.encerrar()
		if !ok {
			continue
		}
		secs := time.Since(start).Seconds()
		var hashrate uint64
		if secs > 0 {
			hashrate = uint64(float64(counter.Load()) / secs)
		}
		payload, _ := json.Marshal(map[string]interface{}{
			"address": cfg.Wallet, "index": w.NextIndex, "prev_hash": w.PrevHash,
			"timestamp": ts, "nonce": nonce, "hash": hash, "hashrate": hashrate,
		})
		resp, err := client.Post(cfg.Pool+"/mine/submit", "application/json", bytes.NewReader(payload))
		if err != nil {
			tela.evento("[%s] Erro ao enviar o bloco. Confira a internet, tentando de novo...", stamp())
			time.Sleep(5 * time.Second)
			continue
		}
		var res map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&res)
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK:
			tela.evento("[%s] [SUCESSO] Bloco #%d minerado! +%g ECO enviados para sua carteira.", stamp(), w.NextIndex, reward)
			rewardUnits := parseUnits(w.RewardUnits)
			if rewardUnits == 0 {
				rewardUnits = uint64(reward * ecoScale)
			}
			sess.addBlock(rewardUnits)
			printStats(client, cfg, sess, tela)
			lastStatsBlock = w.NextIndex
		case http.StatusTooManyRequests:
			tela.evento("[%s] Outro minerador fechou o bloco antes. Aguardando o proximo...", stamp())
		case http.StatusConflict:
			tela.evento("[%s] Bloco ja minerado na rede. Sincronizando o proximo...", stamp())
		case http.StatusNotFound:
			tela.evento("[%s] Carteira nao encontrada. Crie ou entre na carteira web pelas 12 palavras uma vez.", stamp())
			time.Sleep(10 * time.Second)
		default:
			tela.evento("[%s] Servidor recusou o bloco (%d). Tentando de novo...", stamp(), resp.StatusCode)
			time.Sleep(5 * time.Second)
		}
	}
}

// velocidadeJanela devolve MH/s apenas do intervalo medido
// (hashes feitos na janela / segundos da janela).
func velocidadeJanela(atual, anterior uint64, secs float64) float64 {
	if secs <= 0 || atual < anterior {
		return 0
	}
	return float64(atual-anterior) / secs / 1e6
}

func waitEnter() {
	fmt.Println("Aperte Enter para fechar.")
	var line string
	fmt.Scanln(&line)
}
