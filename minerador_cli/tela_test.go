package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestTelaVivaTerminalUmaLinhaSo(t *testing.T) {
	var buf bytes.Buffer
	tela := &telaViva{w: &buf, terminal: true, agora: time.Now}
	tela.atualizar("Minerando bloco #183 | tempo 00:01")
	tela.atualizar("Minerando bloco #183 | tempo 00:02")
	tela.atualizar("curta")
	saida := buf.String()
	if strings.Count(saida, "\n") != 0 {
		t.Errorf("linha viva nao pode quebrar linha, saida %q", saida)
	}
	if strings.Count(saida, "\r") != 3 {
		t.Errorf("esperava 3 redesenhos com retorno de carro, saida %q", saida)
	}
	tela.evento("[SUCESSO] Bloco #183 minerado!")
	if !strings.Contains(buf.String(), "\n[SUCESSO] Bloco #183 minerado!\n") {
		t.Errorf("evento devia fechar a linha viva e sair em linha propria, saida %q", buf.String())
	}
}

func TestTelaVivaSemTerminalResumoPorMinuto(t *testing.T) {
	var buf bytes.Buffer
	agora := time.Unix(1000, 0)
	tela := &telaViva{w: &buf, terminal: false, agora: func() time.Time { return agora }}
	for i := 0; i < 30; i++ {
		tela.atualizar("Minerando...")
		agora = agora.Add(time.Second)
	}
	if n := strings.Count(buf.String(), "\n"); n != 1 {
		t.Errorf("sem terminal: %d linhas em 30s, quer no maximo 1 por minuto", n)
	}
	agora = agora.Add(31 * time.Second)
	tela.atualizar("Minerando...")
	if n := strings.Count(buf.String(), "\n"); n != 2 {
		t.Errorf("sem terminal: depois de 1 minuto devia sair outro resumo, linhas=%d", n)
	}
	if strings.Contains(buf.String(), "\r") {
		t.Errorf("sem terminal nao pode usar retorno de carro: %q", buf.String())
	}
}

func TestFormatContadorETentativas(t *testing.T) {
	if got := formatContador(83); got != "01:23" {
		t.Errorf("formatContador(83) = %q, quer 01:23", got)
	}
	if got := formatContador(539); got != "08:59" {
		t.Errorf("formatContador(539) = %q, quer 08:59", got)
	}
	if got := formatTentativas(83400000); got != "83,4 milhoes" {
		t.Errorf("formatTentativas = %q, quer 83,4 milhoes", got)
	}
	if got := formatTentativas(12300); got != "12,3 mil" {
		t.Errorf("formatTentativas = %q, quer 12,3 mil", got)
	}
	linha := linhaMinerando(183, 83, 1.0, 83400000)
	for _, quer := range []string{"Minerando bloco #183", "tempo 01:23", "velocidade 1,00 MH/s", "tentativas 83,4 milhoes"} {
		if !strings.Contains(linha, quer) {
			t.Errorf("linha %q nao contem %q", linha, quer)
		}
	}
	espera := linhaAguardando(539, 182)
	if !strings.Contains(espera, "Aguardando o proximo bloco: 08:59") || !strings.Contains(espera, "bloco atual #182") {
		t.Errorf("linha de espera inesperada: %q", espera)
	}
}
