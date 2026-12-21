package main

import "testing"

func TestFormatEcoUnits(t *testing.T) {
	cases := []struct {
		units uint64
		want  string
	}{
		{0, "0"},
		{24000000, "240"},
		{5000000, "50"},
		{189000, "1,89000"},
		{1, "0,00001"},
		{123456789, "1.234,56789"},
		{3000000000000000, "30.000.000.000"},
	}
	for _, c := range cases {
		if got := formatEcoUnits(c.units); got != c.want {
			t.Errorf("formatEcoUnits(%d) = %q, quer %q", c.units, got, c.want)
		}
	}
}

func TestSessionContaBlocos(t *testing.T) {
	s := &session{}
	s.addBlock(5000000) // +50 ECO
	s.addBlock(5000000) // +50 ECO
	if s.blocks != 2 {
		t.Errorf("blocos = %d, quer 2", s.blocks)
	}
	if got := formatEcoUnits(s.units); got != "100" {
		t.Errorf("total da sessao = %q ECO, quer 100", got)
	}
}

func TestVelocidadeJanela(t *testing.T) {
	// 8 milhoes de hashes em 10s = 0,80 MH/s na janela
	if got := velocidadeJanela(8000000, 0, 10); got != 0.8 {
		t.Errorf("velocidadeJanela = %v, quer 0.8", got)
	}
	// Janela seguinte mais lenta aparece na hora, sem media acumulada:
	// de 8M para 13M em 10s = 0,50 MH/s
	if got := velocidadeJanela(13000000, 8000000, 10); got != 0.5 {
		t.Errorf("velocidadeJanela = %v, quer 0.5", got)
	}
	if got := velocidadeJanela(100, 100, 0); got != 0 {
		t.Errorf("velocidadeJanela sem tempo = %v, quer 0", got)
	}
}

func TestParseUnits(t *testing.T) {
	if got := parseUnits("24000000"); got != 24000000 {
		t.Errorf("parseUnits = %d, quer 24000000", got)
	}
	if got := parseUnits(""); got != 0 {
		t.Errorf("parseUnits vazio = %d, quer 0", got)
	}
	if got := parseUnits("abc"); got != 0 {
		t.Errorf("parseUnits invalido = %d, quer 0", got)
	}
}
