package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestTelaVivaNodeUmaLinhaSo(t *testing.T) {
	var buf bytes.Buffer
	tela := &telaViva{w: &buf, terminal: true, agora: time.Now}
	tela.atualizar(linhaStatusNode(182, "8.940", 0, true))
	tela.atualizar(linhaStatusNode(183, "8.990", 1, true))
	if strings.Count(buf.String(), "\n") != 0 {
		t.Errorf("status vivo nao pode quebrar linha: %q", buf.String())
	}
	tela.evento("[OK] Sincronizado: bloco #183")
	if !strings.Contains(buf.String(), "\n[OK] Sincronizado: bloco #183\n") {
		t.Errorf("evento devia sair em linha propria: %q", buf.String())
	}
	if got := linhaStatusNode(182, "8.940", 0, false); !strings.Contains(got, "semente: sem contato agora") {
		t.Errorf("linha de status inesperada: %q", got)
	}
}

func TestTelaVivaNodeSemTerminalResumoPorMinuto(t *testing.T) {
	var buf bytes.Buffer
	agora := time.Unix(2000, 0)
	tela := &telaViva{w: &buf, terminal: false, agora: func() time.Time { return agora }}
	for i := 0; i < 12; i++ {
		tela.atualizar("status")
		agora = agora.Add(5 * time.Second)
	}
	if n := strings.Count(buf.String(), "\n"); n != 1 {
		t.Errorf("sem terminal: %d linhas em 60s, quer no maximo 1 por minuto", n)
	}
}
