package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// telaViva mostra UMA linha que se atualiza no mesmo lugar (retorno de
// carro), para a velocidade/contador não encher a tela do CMD com uma
// linha nova a cada poucos segundos. Linhas definitivas (sucesso, erro,
// saldo) continuam saindo como linhas normais via evento().
//
// Quando a saída não é um terminal (teste, log redirecionado), não usa
// retorno de carro: imprime no máximo um resumo por minuto.
type telaViva struct {
	mu            sync.Mutex
	w             io.Writer
	terminal      bool
	ativa         bool
	ultimaLargura int
	ultimoResumo  time.Time
	agora         func() time.Time
}

func novaTelaViva() *telaViva {
	terminal := false
	if info, err := os.Stdout.Stat(); err == nil {
		terminal = info.Mode()&os.ModeCharDevice != 0
	}
	return &telaViva{w: os.Stdout, terminal: terminal, agora: time.Now}
}

// atualizar redesenha a linha viva no mesmo lugar. Fora de terminal,
// imprime um resumo no máximo uma vez por minuto.
func (t *telaViva) atualizar(texto string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.terminal {
		largura := len([]rune(texto))
		espacos := ""
		if t.ultimaLargura > largura {
			espacos = strings.Repeat(" ", t.ultimaLargura-largura)
		}
		fmt.Fprintf(t.w, "\r%s%s", texto, espacos)
		t.ultimaLargura = largura
		t.ativa = true
		return
	}
	agora := t.agora()
	if t.ultimoResumo.IsZero() || agora.Sub(t.ultimoResumo) >= time.Minute {
		fmt.Fprintln(t.w, texto)
		t.ultimoResumo = agora
	}
}

// encerrar fecha a linha viva (quebra a linha) para a próxima linha
// definitiva não ficar colada nela.
func (t *telaViva) encerrar() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.encerrarLocked()
}

func (t *telaViva) encerrarLocked() {
	if t.terminal && t.ativa {
		fmt.Fprintln(t.w)
	}
	t.ativa = false
	t.ultimaLargura = 0
	t.ultimoResumo = time.Time{}
}

// evento imprime uma linha definitiva, fechando antes a linha viva.
func (t *telaViva) evento(format string, args ...interface{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.encerrarLocked()
	fmt.Fprintf(t.w, format+"\n", args...)
}

// formatContador mostra segundos como mm:ss (ou h:mm:ss depois de 1h).
func formatContador(segundos int64) string {
	if segundos < 0 {
		segundos = 0
	}
	if segundos >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", segundos/3600, (segundos%3600)/60, segundos%60)
	}
	return fmt.Sprintf("%02d:%02d", segundos/60, segundos%60)
}

// formatTentativas mostra o total de tentativas de forma simples:
// 950, 12,3 mil, 83,4 milhões.
func formatTentativas(n uint64) string {
	virgula := func(v float64) string {
		return strings.Replace(fmt.Sprintf("%.1f", v), ".", ",", 1)
	}
	switch {
	case n >= 1000000:
		return virgula(float64(n)/1e6) + " milhoes"
	case n >= 1000:
		return virgula(float64(n)/1e3) + " mil"
	default:
		return fmt.Sprintf("%d", n)
	}
}

// linhaMinerando é a linha viva durante a mineração de um bloco.
func linhaMinerando(bloco int, tempoSegundos int64, velocidadeMHs float64, tentativas uint64) string {
	vel := strings.Replace(fmt.Sprintf("%.2f", velocidadeMHs), ".", ",", 1)
	return fmt.Sprintf("[%s] Minerando bloco #%d | tempo %s | velocidade %s MH/s | tentativas %s",
		stamp(), bloco, formatContador(tempoSegundos), vel, formatTentativas(tentativas))
}

// linhaAguardando é a linha viva da espera entre blocos, com o
// contador regressivo andando na mesma linha.
func linhaAguardando(restanteSegundos int64, blocoAtual int) string {
	return fmt.Sprintf("[%s] Aguardando o proximo bloco: %s | bloco atual #%d",
		stamp(), formatContador(restanteSegundos), blocoAtual)
}
