# EcoPacto (ECO)

Moeda digital em fase inicial: servidor em Go (Railway), carteira web,
explorador e minerador de PC com prova de trabalho SHA-256.
Detalhes e regras: [WHITEPAPER-melhorado.md](WHITEPAPER-melhorado.md).

Carteira pública: https://moeda-ecopacto.vercel.app · Servidor da rede: https://ecopacto-api-production.up.railway.app

> **Preço P2P pausado nesta fase:** a carteira mostra só o envio simples,
> sem card de preço de mercado. O desenho do preço consensual (nascer das
> negociações entre pessoas, sem valor inventado e sem promessa de retorno)
> continua guardado no servidor e pode voltar se a comunidade quiser.
> Status: mainnet beta, saldos/transferências coordenados pelo servidor
> central nesta fase (full node valida a cadeia). Detalhes no whitepaper.

## Valores decimais (5 casas)

- **1 ECO = 100.000 unidades mínimas.** Dá para enviar valores quebrados,
  ex.: `1,89000` ECO. Máximo de 5 casas decimais.
- Por dentro o servidor guarda tudo em unidades mínimas inteiras — saldo
  nunca é número fracionário de computador (float), então não há erro de
  arredondamento.
- Taxa de 2% calculada na unidade mínima, arredondada para baixo:
  débito = valor + taxa, crédito = valor, queima = taxa.
- Recompensa por bloco: 50 → 25 → 12,50000 → 6,25000 → 0 ECO
  (halving a cada 3 anos, fim da emissão no ano 12), com bloco alvo
  a cada 10 minutos e teto máximo de 30 bilhões de ECO.
- **Sem reserva administrativa nem pré-mineração** (removida em
  2026-12-16, preservando o já minerado): toda ECO nasce minerando.
  A escassez vem do ritmo lento de emissão (7.200 ECO/dia no início).
- Saldos antigos em ECO inteiro migraram sem perda (10 → 10,00000 ECO).
- **Minerador antigo continua funcionando**: os endpoints e o payload de
  mineração não mudaram, e `/mine/work` mantém o campo `reward` inteiro
  para ele. O valor exato vai em `reward_eco` / `reward_units` e é o
  creditado no saldo. Atualizar o minerador não apaga moedas: as moedas
  ficam no servidor, não no programa do minerador.

## Persistência: as moedas não somem em atualização ⚠️

Os saldos e blocos ficam num arquivo JSON (`blockchain.db`). Se ele ficar
no disco comum do contêiner, **um redeploy na Railway pode apagar tudo**.
Para isso não acontecer, o banco precisa ficar num **volume persistente**:

### Passo a passo na Railway (primeira vez)

1. **Antes de qualquer mudança, baixe um backup do banco atual:**
   `GET /admin/backup` com o cabeçalho `X-Admin-Key: <chave admin>`
   (a mesma definida na variável `ADMIN_KEY` da Railway). Guarde o arquivo
   fora da Railway.
2. No projeto da Railway, crie um **Volume** e monte em **`/data`**
   (Settings → Volumes → Add Volume → mount path `/data`).
3. Defina a variável de ambiente **`ECOPACTO_DB_PATH=/data/blockchain.db`**
   (alternativa: `DATA_DIR=/data`).
4. Faça o redeploy. Na subida, se o volume estiver vazio e ainda existir
   o banco antigo ao lado do executável, o servidor copia sozinho.
5. **Se os saldos começarem do zero** (volume novo e disco antigo já
   apagado), restaure o backup do passo 1:
   `POST /admin/restore` com `X-Admin-Key` e o arquivo de backup no corpo.
   O estado atual é copiado para `backups/` antes de ser substituído.
6. Confira: abra a carteira/explorador e compare saldo e altura do bloco
   com o que era antes. Só então considere a troca concluída.

### Backups automáticos

- A cada gravação (no máximo 1 por hora) e na subida do servidor, uma
  cópia datada vai para **`backups/` ao lado do banco**
  (ex.: `/data/backups/blockchain-20261214-140000.000000000.db`).
- Mantém os **últimos 20**; os mais antigos são apagados (rotação).
- Falha de backup não trava o servidor, só aparece no log.
- `GET /admin/backup` (admin) baixa o banco atual na hora e também grava
  uma cópia em `backups/`. Baixe de tempos em tempos e guarde fora da
  Railway: volume protege de redeploy, não de apagar o projeto.

### Variáveis de ambiente

| Variável | Uso |
|---|---|
| `ECOPACTO_DB_PATH` | Caminho completo do banco (ex.: `/data/blockchain.db`) |
| `DATA_DIR` | Pasta do banco (alternativa; banco vira `$DATA_DIR/blockchain.db`) |
| `ADMIN_KEY` | Chave admin (backup/restore). **Obrigatória na Railway** para os endpoints admin funcionarem; sem ela eles ficam desativados (401) e o resto do servidor funciona normal. Não existe chave padrão no código — a antiga que estava no código deve ser considerada exposta e trocada por uma nova, forte, definida só na Railway (nunca no chat nem no repositório). |
| `MASTER_EMAILS` | E-mails do dono da carteira admin, separados por vírgula. Só do ambiente, nunca do código. Sem ela, nenhum e-mail é master: e-mail já vinculado no banco continua entrando na mesma carteira e o login pelas 12 palavras não depende disso. |
| `ECOPACTO_TX_SIGNING_KEY` | Opcional: segredo que assina bloco de transferência para o full node conferir. Sem ela, a assinatura deriva da `ADMIN_KEY` já existente. Nunca no código nem no chat. |
| `PORT` | Porta HTTP (Railway define sozinha) |

Sem nenhuma variável, o banco fica em `./blockchain.db`, como antes —
bom para teste local, **não** para produção.

## Segurança / login

- **Login principal só com as 12 palavras** (sem digitar endereço), com erro
  genérico, limite de tentativas e bloqueio temporário após erros.
  Carteira nova já nasce criando e confirmando as 12 palavras; a
  carteira só é criada na confirmação.
- **Nome e senha locais sempre depois das 12 palavras, nunca antes.**
  A senha (mínimo 8 caracteres, com letra e número) cifra no aparelho
  um token de aparelho revogável e expirável (30 dias); o servidor
  guarda só o hash do token. As 12 palavras nunca ficam no aparelho.
  A carteira trava depois de 2 horas e pede a senha de novo; senha
  esquecida ou aparelho novo: volta pelas 12 palavras e recadastra,
  revogando o token anterior.
- **Google é migração de quem já tinha carteira:** entrar uma vez cai
  na mesma conta (mesmo endereço e saldo), cria/confirma as 12
  palavras e só depois cadastra nome e senha. Sem credential Google
  válido, `/login` responde 401 para qualquer e-mail, sem criar
  carteira nem sessão. Não há atalho por e-mail nem por chave admin.
- O **full node** (fase 2) já existe: programa de janela preta
  (`full_node/`, pacote `ecopacto-full-node-windows.zip` na página da
  carteira) que sincroniza do servidor semente e de pares, guarda
  cópia local da cadeia (`ecopacto-chain.json`) e valida cada bloco
  sozinho (encadeamento, prova de trabalho, dificuldade, tempo,
  recompensa/halving e teto de 30 bilhões), recusando bloco fora da
  regra mesmo vindo do servidor. O gênese e um checkpoint da cadeia
  real são fixos no programa (cadeia de outra rede é recusada), bloco
  de transferência novo precisa da assinatura do servidor central
  para entrar vindo de par (transferência falsa não envenena a cópia
  local) e anúncio de par é assinado, sem URL privada/local. Anuncia presença, troca altura,
  pede blocos que faltam e repassa blocos novos, sem abrir porta no
  roteador. O minerador pode apontar para ele com o campo `"node"`
  no config; sem isso, continua direto no servidor. **Saldos e
  transferências ainda são coordenados pelo servidor central** nesta
  fase — consenso completo só com nodes suficientes. O node nunca
  pede 12 palavras nem senha. Extensão do navegador é a fase 3.
  A rede continua em **mainnet beta**, sem promessa de retorno.
- **Chave admin fora do código:** `ADMIN_KEY` vem só da variável de
  ambiente na Railway. Sem ela, `/admin/backup` e `/admin/restore`
  ficam desativados; o servidor sobe e o resto funciona normalmente.
  A chave antiga que já esteve escrita no código deve ser considerada
  exposta e trocada.
- Arquivos de carteira/senhas não vão para o repositório (ver
  `.gitignore`: `wallet.txt`, `config.json`, `*senha*`, banco, backups).

## Rodar e testar localmente

```bash
go run main.go                 # servidor (banco em ./blockchain.db)
go test main.go main_test.go   # testes do servidor
go build -o minerador.exe ./minerador_cli    # minerador CLI (janela preta)
go build -o ecopacto-node.exe ./full_node    # full node (janela preta)
go test ./full_node/ ./minerador_cli/        # testes do node e do minerador
```

> Os arquivos `minerador_embed.exe` e `node_embed.exe` na raiz são só
> marcadores de texto, não executáveis: o build da Railway
> (`railpack.json`) compila o minerador e o full node Windows reais por
> cima deles antes de compilar o servidor, que embute os dois nos
> downloads. Sem esse build, os downloads respondem indisponível.

## Perfil e 12 palavras

- Clicar no nome/avatar abre o perfil: nome de exibição editável
  (livre, até 40 caracteres) e foto pequena (redimensionada no
  navegador para 128x128; servidor aceita no máximo 60 KB em
  PNG/JPEG/WebP e guarda como imagem embutida no banco, junto do
  backup). Só o dono da sessão edita o próprio perfil.
- Cada carteira tem suas **12 palavras** em português, sorteadas com
  aleatoriedade
  criptográfica e mostradas **uma única vez**. Para ativar, a
  pessoa redigita 3 palavras sorteadas, provando que anotou.
- O servidor guarda **somente salt + hash iterado** da chave: as
  palavras em claro nunca são gravadas, nem em log, nem em backup.
- **Quem tiver as 12 palavras tem a carteira.** Anote em papel,
  guarde em lugar seguro e nunca mande para ninguém.
- Perdeu o papel? No perfil, **"Gerar chave nova"** cria outras
  palavras, exigindo confirmar a identidade com a conta Google de
  novo (mesmo e-mail vinculado) ou com as 12 palavras atuais. As palavras novas
  aparecem abaixo do botão, numeradas, com botão de copiar, e
  somem ao fechar o perfil — não dá para ver de novo. A chave
  antiga continua valendo até confirmar 3 palavras da nova;
  confirmou, **a antiga deixa de valer na hora** e o login local
  anterior é revogado (recadastra nome e senha depois). Saldo,
  endereço e histórico não mudam: as palavras são a porta de entrada.
- Recuperação ("Perdi meu e-mail"): só as 12 palavras, com limite de tentativas e bloqueio temporário.
  Conferindo, a pessoa entra com um e-mail Google novo, que fica
  vinculado à mesma carteira (o antigo sai). Saldo e endereço
  não mudam. A rede continua centralizada num servidor só.

## Minerador CLI simples (.bat, janela preta)

Caminho principal para minerar no Windows, sem app e sem navegador:

1. Crie a carteira na web pelas 12 palavras (ou migre a sua do Google) e copie seu endereço `ECO_...`.
2. Descompacte o pacote do minerador CLI.
3. Cole o endereço no campo `wallet` do `config.json` (ou baixe o
   config já preenchido na página da carteira e coloque na pasta).
4. Dê dois cliques em `minerador.bat`: abre a janela preta do CMD
   mostrando carteira, bloco atual, recompensa (50 ECO), velocidade,
   moedas já mineradas na rede, saldo da carteira e total minerado
   na sessão (sem precisar abrir a carteira web para checar).
5. Deixe a janela aberta minerando. Para parar: Ctrl+C ou feche a
   janela. Achou bloco, aparece `[SUCESSO]`, os 50 ECO caem na
   carteira e o saldo atualizado aparece na janela.

O pacote tem `minerador.exe`, `minerador.bat`, `config.json` de
exemplo e `LEIA-ME.txt` com o passo a passo. Nunca compartilhe sua
chave de recuperação de 12 palavras com ninguém.
