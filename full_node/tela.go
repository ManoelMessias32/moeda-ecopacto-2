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
// carro), para o status não encher a tela do CMD com uma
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

// linhaStatusNode é a linha viva do full node: bloco, oferta, pares e
// contato com o semente, sempre na mesma linha.
func linhaStatusNode(bloco int, oferta string, pares int, sementeOK bool) string {
	semente := "sem contato agora"
	if sementeOK {
		semente = "conectado"
	}
	return fmt.Sprintf("[INFO] Bloco #%d | oferta %s ECO | pares vistos: %d | semente: %s",
		bloco, oferta, pares, semente)
}
