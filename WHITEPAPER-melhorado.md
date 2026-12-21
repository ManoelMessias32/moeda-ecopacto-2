# Whitepaper EcoPacto (ECO) — versão 2.2

> Este texto foi revisado para dizer somente o que o código atual realmente faz.
> Não é promessa de retorno, de preço ou de valorização. A ECO está em fase
> inicial (**mainnet beta**) e pode mudar.

## Segurança operacional

- Login principal só com as 12 palavras (sem digitar endereço), com erro genérico e bloqueio após tentativas erradas. Carteira nova nasce criando e confirmando as palavras. Nome e senha locais são cadastrados somente depois das palavras e protegem, cifrado no aparelho, um token revogável e expirável; as palavras nunca ficam guardadas no servidor nem no aparelho. Quem já tinha carteira pelo Google migra entrando uma vez, na mesma conta. O full node já existe (fase 2, ver seção 9); extensão do navegador é a próxima fase.
- A chave administrativa de backup/restauração (`ADMIN_KEY`) fica somente na variável de ambiente da Railway, fora do código. Sem ela, os endpoints administrativos ficam desativados. A chave antiga que já esteve no código deve ser considerada exposta e trocada.
- **Não existe reserva administrativa nem pré-mineração.** Toda ECO que existe nasceu minerando, igual ao Bitcoin. A antiga reserva de 10 bilhões foi removida em 2026-12-16, preservando tudo que já tinha sido minerado.

## 1. O que é

A EcoPacto é um projeto de moeda digital (ECO) criado para estudar e
usar, de forma simples, conceitos de blockchain: carteira, transferência,
mineração por prova de trabalho (PoW) e explorador público de blocos.

Hoje saldos e transferências ainda são coordenados por **um servidor
central**, mas o **full node** já existe: qualquer pessoa pode baixar o
programa, guardar uma cópia da cadeia no próprio PC e validar cada bloco
sozinha (encadeamento, prova de trabalho, dificuldade, tempo, recompensa
e teto), recusando bloco fora da regra mesmo vindo do servidor. Os nodes
anunciam presença, trocam altura, pedem os blocos que faltam e repassam
blocos novos. Isso é importante dizer com clareza: a rede **ainda não é
descentralizada** como o Bitcoin — consenso completo, sem servidor
central, só com nodes suficientes. Descentralização total é meta futura,
não característica atual.

## 2. A moeda ECO

- Nome: EcoPacto — símbolo: **ECO**
- Uso atual: transferências entre carteiras da rede, recompensa de mineração
  e taxa de transação.
- Não há preço oficial nem garantia de compra ou venda. O desenho do preço
  consensual P2P (seção 6) está pausado e escondido da tela nesta fase;
  nenhum preço é exibido. Qualquer negociação é por conta e risco de quem
  negocia.

## 3. Oferta (tokenomics) — como o código funciona hoje

| Item | Valor no código |
|---|---|
| Oferta máxima (teto) | 30.000.000.000 ECO (30 bilhões) |
| Reserva administrativa | **Não existe.** Sem pré-mineração: a carteira do criador nasce zerada, igual à de todo mundo |
| Emissão | Somente por mineração, até o teto de 30 bilhões |
| Recompensa inicial | 50 ECO por bloco minerado |
| Intervalo alvo entre blocos | 10 minutos |
| Taxa de transação | 2% sobre o valor enviado, pagos por quem envia |
| Queima | Os 2% da taxa são queimados (saem de circulação) |

Observações honestas:

- A escassez vem do **ritmo lento de emissão**: 50 ECO a cada 10
  minutos são 7.200 ECO por dia no início, caindo pela metade a cada
  3 anos. O teto de 30 bilhões é o limite máximo que nunca pode ser
  ultrapassado; nesse ritmo, a emissão anual é uma fração pequena dele.
- A oferta máxima está travada no código do servidor. Como o servidor é
  central e o código pode ser atualizado pelo mantenedor, a trava vale
  enquanto essa regra for mantida e publicada — não é uma garantia
  matemática independente.
- A ECO tem **5 casas decimais**: 1 ECO = 100.000 unidades mínimas.
  Dá para enviar valores quebrados como **1,89000 ECO**. Por dentro, o
  servidor guarda tudo em unidades mínimas inteiras (sem número
  fracionário de computador), então nenhuma fração se perde em
  arredondamento de ponto flutuante.
- A taxa de 2% é calculada na unidade mínima, arredondada para baixo:
  quem envia paga valor + taxa, quem recebe recebe o valor, e a taxa é
  queimada. Nenhuma unidade é criada nem some na conta.

## 4. Mineração

- O minerador principal é o **CLI simples** (janela preta do CMD):
  no Windows, descompactar a pasta, colar o endereço da carteira no
  `config.json` e dar dois cliques no `minerador.bat`. Ele pede um
  "trabalho" ao servidor, procura um hash SHA-256 abaixo do alvo
  (prova de trabalho) e envia o bloco. O servidor confere a prova
  antes de creditar a recompensa. O minerador com tela continua
  funcionando.
- O **bloco alvo é a cada 10 minutos**: após um bloco, há uma espera
  mínima de 9 minutos e a resolução mira cerca de 1 minuto.
- A **dificuldade se ajusta a cada bloco**, proporcional ao tempo de
  resolução (passo limitado entre 1/4 e 4x por bloco), para funcionar
  bem com poucos mineradores sem travar a rede por horas e sem
  disparar blocos em sequência quando entra muita gente.
- Para minerar, a carteira precisa existir na rede: crie a carteira web
  pelas 12 palavras (ou migre a sua do Google) e use esse endereço
  `ECO_...` no minerador.

## 5. Redução da recompensa (halving)

A recompensa cai pela metade a cada **3 anos**, contados do bloco inicial:

| Período | Recompensa por bloco |
|---|---|
| Anos 0–3 | 50 ECO |
| Anos 3–6 | 25 ECO |
| Anos 6–9 | 12,50000 ECO |
| Anos 9–12 | 6,25000 ECO |
| A partir do ano 12 | 0 ECO (fim da emissão por mineração) |

> Com as 5 casas decimais, a metade é exata: 50 → 25 → 12,50000 → 6,25000 → 0.
> Saldos antigos em ECO inteiro foram convertidos sem perda (10 virou
> 10,00000 ECO) e o minerador antigo continua minerando e recebendo.

## 6. Preço consensual P2P (como o valor nasce) — pausado nesta fase

A ECO **não tem preço oficial nem preço inventado** pelo projeto. O desenho
é o valor ser formado pelas negociações entre pessoas: quem negocia poderia
registrar o valor combinado em USD — por exemplo, 10 ECO por 1 USD, ou
3 ECO por 1 USD. Transferência simples, sem valor combinado, não afeta o
preço.

> **Estado atual:** nesta fase o preço P2P está **pausado e escondido da
> tela**. A carteira mostra só o envio simples, sem card de mercado, e
> nenhum preço é exibido ou formado enquanto estiver pausado. O mecanismo
> (registro de negociações, mediana e travas) continua guardado no
> servidor, dormente, e pode voltar se a comunidade quiser, sem refazer
> o desenho. Isso não muda saldo, emissão nem mineração, e não é promessa
> de retorno.

Como o servidor calcula e protege esse preço:

- **Mediana das últimas negociações:** o preço de mercado (quando religar) é a
  mediana do preço por ECO das últimas 50 negociações P2P registradas.
  Usar a mediana (e não a média) faz uma negociação isolada fora da curva
  pesar pouco no resultado.
- **Primeiras negociações livres:** enquanto não houver pelo menos
  3 negociações registradas, não existe preço de referência e nenhum valor
  é inventado. É o consenso inicial
  que cria a primeira referência.
- **Travas de 3x no servidor:** depois que a referência se forma (3 ou mais
  negociações), o servidor rejeita novas negociações P2P com preço por ECO
  acima de 3x ou abaixo de 1/3 da referência. A trava vale no servidor,
  para qualquer cliente — não é só um aviso na tela.
- **Transparência (quando religar):** a carteira voltaria a mostrar preço,
  variação de 24h (quando há base de comparação), volume negociado em 24h,
  valor de mercado estimado (preço × oferta circulante) e as últimas
  negociações que formaram o preço. Enquanto estiver pausado, nada disso
  aparece na tela.

Limites honestos deste mecanismo:

- O valor em USD de cada negociação é **declarado por quem envia** e não é
  conferido fora da rede (o servidor não vê o pagamento em dólar). Uma
  mesma pessoa com duas contas poderia simular negociações; a mediana e as
  travas de 3x reduzem esse risco, mas não eliminam.
- Com poucas negociações, o preço é frágil e pode oscilar muito.
- Preço formado no passado **não é promessa** de preço futuro, de liquidez
  ou de retorno.

## 7. Carteira e segurança (estado atual)

- O acesso à carteira web é feito só com as **12 palavras** (sem digitar endereço); carteira nova já nasce criando e confirmando as palavras.
  Depois das palavras, a pessoa cadastra **nome e senha locais** para
  desbloquear aquele aparelho, com trava a cada 2 horas. A senha cifra
  um token de aparelho revogável e expirável; o servidor guarda só o
  hash do token e das palavras. Quem já tinha carteira pelo Google
  migra entrando uma vez, na mesma conta, sem perder saldo.
- Não existe hoje chave privada/seed controlada pelo usuário: as 12
  palavras são a credencial de entrada conferida pelo servidor, e a
  custódia continua do servidor. Quem usa precisa confiar no operador
  da rede nesta fase.
- O explorador mostra blocos, transações e estatísticas da rede.
- Os saldos e blocos ficam num arquivo de banco no servidor, gravado de
  forma atômica, com **backups automáticos datados** (últimos 20) e
  caminho configurável para **volume persistente** — atualizar o servidor
  ou o minerador não apaga moedas já mineradas. O procedimento de
  operação (volume + backup) está no README do repositório.

## 8. O que ainda NÃO existe (para não gerar expectativa errada)

- Consenso completo/descentralização total: o full node valida e guarda
  a cadeia, mas saldos e transferências ainda são coordenados pelo
  servidor central nesta fase.
- Extensão do navegador estilo MetaMask (próxima fase).
- Confirmação do pagamento em USD fora da rede: o valor da negociação P2P é
  declarado por quem envia (ver limites na seção 6).
- Mercado organizado/corretora: o preço é só a referência das negociações
  P2P registradas na própria rede.
- Aplicativo móvel oficial publicado nas lojas.
- Garantia de liquidez, listagem em corretora ou valor de mercado.

## 9. Roteiro (intenções, sem prazo garantido)

1. **Fase 1 (feita):** carteira web na rede (login só pelas 12
   palavras em quadradinhos, nome e senha locais depois das palavras,
   migração pelo Google para contas antigas), explorador e minerador
   CLI simples funcionando, com servidor central coordenando saldos.
2. **Fase 2 (feita):** full node para PC comum (janela preta, .bat):
   sincroniza do servidor semente e de pares, guarda cópia local da
   cadeia, valida cada bloco sozinho, anuncia presença, repassa
   blocos novos e aceita o minerador apontando para ele. O gênese e
   um checkpoint da cadeia real são fixos no programa; bloco de
   transferência novo é assinado pelo servidor central e o node
   recusa transferência sem assinatura vinda de par, para ninguém
   envenenar a cópia local de outra pessoa. Anúncio de par também é
   assinado e não aceita endereço privado/local. Saldos e
   transferências continuam no servidor central nesta fase.
3. **Fase 3 (próxima):** extensão do navegador estilo MetaMask.
4. **Futuro:** consenso completo com nodes suficientes e novas
   utilidades, sempre atualizando este documento quando algo sair do
   papel. Ninguém perde moedas nessas passagens: carteira, endereço,
   saldo e histórico continuam os mesmos.

## 10. Riscos

Moedas digitais em fase inicial têm risco alto: falhas de software, perda de
dados do servidor, mudanças de regra e ausência total de valor de mercado.
Nunca coloque dinheiro que você não pode perder. Este documento é informativo
e não é recomendação de investimento.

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
  anterior é revogado. Saldo, endereço e histórico não mudam: as
  palavras são a porta de entrada.
- Recuperação ("Perdi meu e-mail"): só as 12 palavras, com limite de tentativas e bloqueio temporário.
  Conferindo, a pessoa entra com um e-mail Google novo, que fica
  vinculado à mesma carteira (o antigo sai). Saldo e endereço
  não mudam. A rede continua centralizada num servidor só.
