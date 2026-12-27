# netkitty-lg — lg.netkitty.dev

Looking Glass + живое состояние тестируемых VPS + отчёты [hostwatch](https://github.com/PalMeany/hostwatch).

- **Looking Glass**: `ping`, `MTR` (или `traceroute`/`tracepath`, если mtr нет), `Traceroute` — выполняются на выбранном VPS, вывод стримится в браузер построчно (SSE). `BGP / ASN` — на хабе через RIPEstat (префикс, origin AS, RPKI, whois, анонсы и апстримы ASN), на VPS ничего не нужно.
- **Прямая загрузка и тест веб-страницы (опционально)**: `lg-agent` может слушать `:80/:443` с автоматическим Let's Encrypt на поддомене (например `alterra.lg.netkitty.dev`), отдавать страницу-заглушку с 15-секундной анимацией и редиректом на `lg.netkitty.dev`, а также потоковые тестовые файлы `10M / 100M / 1G` на лету без записи на диск (`/dl/10M`, `/dl/100M`, `/dl/1G`).
- **Состояние сервера (Live)**: паспорт железа (CPU, ядра, RAM, диск, виртуализация, ОС, ядро, аптайм, **открытые публичные IPv4/IPv6 с кнопкой копирования**), метрики раз в 3 с: CPU total/user/sys/iowait/**steal**, RAM/кэш/swap, Load Average, диск, сеть RX/TX, sparkline-графики за 30 минут.
- **Результаты теста [tested-cli](https://github.com/PalMeany/tested-cli)**: на странице сервера — итоговая оценка и вердикт, оценки по областям с причинами, система, CPU (single/multi, steal/оверселл, sustained), диск (4K/seq, латентность), сеть (RTT до зеркал, скорость, bufferbloat), IP (ASN/гео, сервисы, DNSBL, DTIH, DPI) и long-прогон; переключатель прогонов (до 20 последних на сервер) и скачивание raw JSON. В списке серверов — бейдж с оценкой.
- **Репорты hostwatch**: паузы VM / live-миграции, скачки часов, steal/iowait, смена CPU/железа, смена DMI/PCI/MAC, неожиданные ребуты, сеть, дрейф производительности. Фильтр по уровню, разворачиваемые детали «было → стало».

```
 браузер ──HTTPS──▶ nginx ──▶ lg-hub (Go, SQLite, embed UI)
                                ▲  ▲
          исходящий WSS (Bearer)│  │HTTPS POST /api/nodes/{id}/events|metrics (Bearer)
                         lg-agent  hostwatch (Python, stdlib)
                         └──── тестируемый VPS ────┘
```

Агент сам подключается к хабу (исходящий WebSocket с автопереподключением и backoff), поэтому на тестируемых VPS не нужно открывать входящие порты, работает и за NAT. `hostwatch` полностью независим: он шлёт события прямо в хаб по HTTPS и при недоступности хаба копит их в локальном spool, а хаб дедуплицирует по `event.id`.

## Сборка

Нужен Go ≥ 1.22 (проверено на 1.27). Без CGO: SQLite — pure-Go `modernc.org/sqlite`, WebSocket — `github.com/coder/websocket`.

```sh
make test        # go test ./... (вкл. e2e агент↔хаб, SSE, BGP на моке RIPEstat)
make build       # bin/lg-hub, bin/lg-agent под текущую ОС
make cross       # dist/lg-hub-linux-{amd64,arm64}, dist/dl/lg-agent-linux-{amd64,arm64} + dist/dl/SHA256SUMS
make run         # локальный хаб на 127.0.0.1:8088 (ADMIN_TOKEN=dev-admin-token-0123456789)
```

## Деплой на 81.90.20.19 (lg.netkitty.dev)

1. DNS: `A lg.netkitty.dev → 81.90.20.19` (и AAAA, если есть IPv6 — тогда агенты определят и свой IPv6 через `/api/myip`; без AAAA агент берёт IPv6 с интерфейса).
2. Файлы:
   ```sh
   make cross
   scp dist/lg-hub-linux-amd64 root@81.90.20.19:/opt/lg-hub/lg-hub
   scp -r dist/dl root@81.90.20.19:/opt/lg-hub/dl
   scp deploy/lg-hub.service root@81.90.20.19:/etc/systemd/system/
   scp deploy/nginx-lg.netkitty.dev.conf root@81.90.20.19:/etc/nginx/sites-available/lg.netkitty.dev
   ```
3. На сервере:
   ```sh
   install -m 600 /dev/null /etc/lg-hub.env
   echo "ADMIN_TOKEN=$(openssl rand -hex 24)" >> /etc/lg-hub.env   # сохраните токен
   systemctl daemon-reload && systemctl enable --now lg-hub
   certbot certonly --webroot -w /var/www/letsencrypt -d lg.netkitty.dev   # или certbot --nginx
   ln -s /etc/nginx/sites-available/lg.netkitty.dev /etc/nginx/sites-enabled/
   nginx -t && systemctl reload nginx
   curl -s https://lg.netkitty.dev/api/health
   ```
   Хаб слушает только `127.0.0.1:8088`; nginx проксирует `/api/agent/ws` (WebSocket upgrade, таймаут 1 ч) и `/api/lg` (SSE, буферизация выключена). Флаг `-trust-proxy` берёт IP клиента из `X-Real-IP` только если TCP-пир — loopback.

## Добавить тестируемый сервер

```sh
ADMIN=...   # из /etc/lg-hub.env
curl -s -H "Authorization: Bearer $ADMIN" -X POST https://lg.netkitty.dev/api/admin/nodes -d '{
  "id": "aeza-fra", "name": "Aeza", "provider": "Aeza", "location": "Франкфурт, DE", "tariff": "2 vCPU / 4 GB"
}'
```

Ответ содержит `token` (показывается один раз — в базе хранится только sha256) и готовые one-liner'ы:

```sh
# lg-agent (Looking Glass + live-метрики): ставит бинарник с проверкой SHA256, mtr/traceroute и systemd-сервис
# опционально --public-host alterra.lg.netkitty.dev включает HTTPS (:443, авто-LE) со страницей-заглушкой и загрузкой 10M/100M/1G
curl -fsSL https://lg.netkitty.dev/install-agent.sh | sudo sh -s -- --hub https://lg.netkitty.dev --token nk_... [--public-host alterra.lg.netkitty.dev]
# hostwatch (детектор миграций), код ставится из публичного репозитория
curl -fsSL https://raw.githubusercontent.com/PalMeany/hostwatch/main/install.sh | sudo sh -s -- \
  --non-interactive --hub https://lg.netkitty.dev --node-id aeza-fra --node-token nk_... [--tg-token ... --tg-chat ...]
```

То же самое без curl — веб-админка **`/admin`** (https://lg.netkitty.dev/admin, ссылок на неё с сайта нет, `noindex`): вход по `ADMIN_TOKEN` (хранится в localStorage браузера, «Выйти» стирает), список узлов со статусом, создание/правка/удаление, перевыпуск токена, команды установки с кнопками копирования (сразу после создания — с настоящим токеном), загрузка `tested.json` файлом/drag&drop/вставкой и удаление отчётов.

Остальное админ-API (все с `Authorization: Bearer $ADMIN_TOKEN`):

| Метод | Путь | Что делает |
|---|---|---|
| GET | `/api/admin/nodes` | список узлов (как `/api/nodes` + `sort`, `created_at`, `manual_ipv4/6`) |
| POST | `/api/admin/nodes` | создать (`id`: `[a-z0-9-]`, до 32) → токен + команды установки |
| PATCH | `/api/admin/nodes/{id}` | изменить `name, provider, location, tariff, note, sort, ipv4, ipv6` (ручной override IP) |
| DELETE | `/api/admin/nodes/{id}` | удалить узел с метриками и событиями |
| POST | `/api/admin/nodes/{id}/token` | перевыпустить токен (старый сразу перестаёт работать, сессия агента рвётся) |
| GET | `/api/admin/nodes/{id}/install` | команды установки с плейсхолдером `<TOKEN>` (`agent`, `hostwatch`, `tested`, `tested_full`, `tested_long`, `uninstall`) |
| POST | `/api/admin/nodes/{id}/tested` | загрузить JSON-отчёт tested-cli вручную |
| DELETE | `/api/admin/nodes/{id}/tested/{rid}` | удалить отчёт tested-cli |

## Результаты tested-cli

`lg-agent` сам следит за файлом **`/var/lib/lg-agent/tested.json`** (флаг `--tested-path` / `LG_TESTED_PATH`; можно указать каталог — тогда берутся все `*.json` в нём; `off` — выключить). Достаточно запустить тест на VPS с записью JSON туда:

```sh
curl -sL tested.netkitty.dev | sudo sh -s -- --json /var/lib/lg-agent/tested.json          # quick, ~30 с
curl -sL full.tested.netkitty.dev | sudo sh -s -- --json /var/lib/lg-agent/tested.json     # --full, 3–5 мин
curl -sL long.tested.netkitty.dev | sudo sh -s -- --duration 2h --json /var/lib/lg-agent/tested.json
```

Агент опрашивает файл раз в 2,5 с; после изменения ждёт 1,5 с, пока размер и mtime перестанут меняться (не читает недописанный файл), проверяет, что это отчёт tested-cli (`tool=tested`, `schema_version`, `profile`, `finished_at`, `verdict`), и отправляет его `POST /api/node/tested` с токеном узла. sha256 уже принятых отчётов хранится в `/var/lib/lg-agent/.tested-sent`, повторно тот же файл не уходит; при сетевой ошибке или 5xx — повтор с бэкоффом 5 с → 5 мин до успеха. Отчёты `--long` больше 4 МБ агент ужимает, выбрасывая посекундные массивы сэмплов (сводки, интервалы и события остаются). Хаб тоже дедуплицирует по `(узел, sha256)` и хранит 20 последних отчётов на узел.

Ручная загрузка (например, отчёт снят до установки агента):

```sh
curl -s -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  --data-binary @tested.json https://lg.netkitty.dev/api/admin/nodes/aeza-fra/tested
# или токеном узла: -H "Authorization: Bearer nk_..." … https://lg.netkitty.dev/api/node/tested
```

Ответ: `{"id":"tr_…","duplicate":false,"score":4.25,"grade":"B","mode":"quick"}`; `score` — среднее оценок областей по шкале tested (A+=6 … F=1).

Удалить агент с VPS: `curl -fsSL https://lg.netkitty.dev/install-agent.sh | sudo sh -s -- --uninstall`.

## API

Публичное (без авторизации): `GET /api/nodes` (у протестированных узлов поле `tested{id,mode,score,grade,verdict,finished_at,received_at,count}`), `GET /api/nodes/{id}`, `GET /api/nodes/{id}/tested[?id=tr_…]` (`{id, latest: <отчёт tested целиком>, reports: [{id,mode,score,grade,verdict,finished_at,received_at}]}`), `GET /api/nodes/{id}/tested/{rid}/raw` (скачать JSON), `GET /api/nodes/{id}/metrics?minutes=30`, `GET /api/nodes/{id}/events?severity=&limit=`, `GET /api/lg?node=&tool=ping|mtr|traceroute|bgp&target=&family=0|4|6` (SSE: `start`, `line`, `done{exit,error}`), `GET /api/myip`, `GET /api/health`.

Для узлов (`Authorization: Bearer <node token>`, токен должен принадлежать именно `{id}`):

- `GET /api/agent/ws` — WebSocket агента. JSON-конверты `proto.Envelope`: агент → `hello{specs}`, `metrics`, `out{task,line}`, `done{task,exit,error}`; хаб → `run{task,tool,target,family}`, `cancel{task}`.
- `POST /api/nodes/{id}/events` — `{"events":[...]}` (до 100) или один объект. Событие: `id` (`[A-Za-z0-9._:-]{1,64}`), `ts` (RFC3339 или unix-секунды), `severity` (`info|warn|critical`), `type` (`[a-z0-9_]{1,48}`), `title`, `details`, `raw` (объекты ≤16 КБ), `host`. Ответ `{"accepted":N,"duplicates":M,"rejected":[...]}`; повтор того же `id` — не ошибка, а `duplicates` (безопасно для доотправки из spool). 5xx → клиент должен повторить.
- `POST /api/node/tested` — сырой JSON отчёта `tested --json` (до 4 МБ), узел определяется по токену; повтор того же файла → `duplicate:true`. То же для админа: `POST /api/admin/nodes/{id}/tested` с `ADMIN_TOKEN`.
- `POST /api/nodes/{id}/metrics` — плоский объект метрик (`cpu_pct, cpu_steal, mem_used, load1, net_rx_bps, …`), используется hostwatch, если агента нет.

## Безопасность

- Цель: только IPv4/IPv6-литерал или доменное имя по RFC 1123 (для BGP ещё `AS123`); запрещены пробелы, флаги (`-…`), любые спецсимволы. Команда собирается как argv-массив для `exec.Command`, без `sh -c`.
- Запрещены приватные и служебные сети (RFC1918, CGNAT, loopback, link-local, multicast, TEST-NET, `::1`, `fc00::/7`, `fe80::/10`, …). Имя резолвится и проверяется **и на хабе, и на агенте**; если хоть один адрес имени приватный — отказ.
- Rate-limit по IP клиента (token bucket: 5 запросов сразу, далее 1 в 6 с), до 2 одновременных задач на узел, таймаут команды 30 с (дети убиваются всей группой процессов), вывод ограничен 500 строками.
- Агент работает как `DynamicUser` с единственной capability `CAP_NET_RAW` и жёстким sandbox systemd; токен узла хранится в `/etc/lg-agent.env` (600). Хаб хранит токены только как sha256, админ-токен сравнивается за константное время.
- Строгий CSP (`script-src 'self'`), без сторонних скриптов и шрифтов.

## Разработка

```
cmd/lg-hub, cmd/lg-agent     точки входа
internal/hub                 HTTP API, WebSocket агентов, SSE Looking Glass, BGP (RIPEstat), админка, rate-limit
internal/agent               сбор метрик из /proc, запуск ping/mtr/traceroute, клиент WebSocket, автоотправка tested.json
internal/target              валидация целей и запрет приватных сетей
internal/store               SQLite (узлы, метрики с ретеншном 48 ч, события — навсегда, 20 последних отчётов tested на узел)
internal/tested              проверка JSON-отчётов tested-cli, ужатие больших long-отчётов
internal/proto               формат сообщений агент↔хаб
web/static                   UI (vanilla JS, без сборки), install-agent.sh
deploy/                      nginx, systemd, пример env
```

Лицензия: MIT с условием [Commons Clause](https://commonsclause.com/): можно свободно пользоваться, менять и распространять, продавать нельзя. Текст в [LICENSE](LICENSE).
