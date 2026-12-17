# GateKeeper

[![CI](https://github.com/proskurnin/GateKeeper/actions/workflows/ci.yml/badge.svg)](https://github.com/proskurnin/GateKeeper/actions/workflows/ci.yml)
![Go](https://img.shields.io/github/go-mod/go-version/proskurnin/GateKeeper)
[![Release](https://img.shields.io/github/v/release/proskurnin/GateKeeper)](https://github.com/proskurnin/GateKeeper/releases)
![License](https://img.shields.io/github/license/proskurnin/GateKeeper)

Расписания доступа для учётных записей сервиса, у которого есть панель управления с API. По расписанию GateKeeper выключает учётную запись в панели и включает её обратно, когда окно заканчивается.

**Язык: Go.** Один статически собранный исполняемый файл: в нём веб-страница, API страницы и планировщик. HTML, JS и CSS встроены в бинарник, база часовых поясов тоже. Из внешних библиотек используется только `golang.org/x/crypto` (scrypt). Python, Node.js и база данных не нужны: состояние хранится в нескольких JSON-файлах.

*Access schedules for accounts of a service with a management API. Written in Go: one static binary with the web page, its API and the scheduler; data in JSON files.*

## Возможности

- **Расписания.** У расписания есть название, дни недели, время «с» и «до» (24 часа) и список учётных записей. Окно через полночь (23:30–07:30) относится к дню, в который начинается.
- **Общий переключатель** «Все расписания» и выключатель у каждого расписания.
- **Ручное управление.** Закрыть доступ на 1 или 3 часа, до 07:00 или пока не откроешь вручную. Открыть доступ на 1 или 3 часа или пока не закроешь. Вернуть учётную запись к расписанию.
- **Журнал** переключений, правок и входов.
- **Защищённые учётные записи** (по префиксу, группе или имени) показываются, но не переключаются.
- **Версии и заметки к выпускам** открываются по нажатию на номер версии.
- **Вход по паролю.**
  - Пароль хранится в виде хеша scrypt.
  - Cookie сессии: HttpOnly, Secure, SameSite=Strict, срок 30 дней.
  - Изменения принимаются только с собственным заголовком и с того же адреса.
  - После 5 неудачных попыток с одного адреса вход блокируется на 15 минут.
  - Заголовки CSP и noindex.

## Как это работает

Планировщик раз в минуту и сразу после любого изменения вычисляет, должен ли у учётной записи быть доступ:

1. Если включён ручной режим и он не истёк, действует он.
2. Иначе, если включены «Все расписания» и сейчас идёт окно хотя бы одного включённого расписания с этой учётной записью, доступ закрывается.
3. Иначе учётная запись не управляется. Если её закрыл сам GateKeeper, он открывает её обратно.

Панель вызывается только при смене состояния. Если учётную запись переключили в панели вручную, она остаётся как есть до следующей смены по расписанию.

### Проверка работы

Каждый проход планировщик записывает `health.json`. Раз в 10 минут, даже когда переключать нечего, он читает список учётных записей из API панели. Так видно, что API отвечает, и что учётные записи из расписаний в панели ещё существуют.

`gatekeeper health` выводит сводку в JSON, ничего не меняет и завершается с кодом 1, если есть проблема:
- планировщик не делал проход дольше 3 минут;
- ошибка прохода или API;
- учётную запись не удаётся переключить;
- учётной записи из расписания нет в панели;
- запущена не та версия, что установлена (службу не перезапустили).

```sh
sudo /opt/gatekeeper/gatekeeper health
```

Для внешнего мониторинга подходят этот вызов, `systemctl is-active gatekeeper` и ответ 401 на `api/state` без входа. Журнал `events.jsonl` — строки JSON `{"t", "kind", "email", "why", "by"}`. Его можно читать снаружи и рассылать уведомления о событиях `off`, `on` и `error`.

### Требования к API панели

- Авторизация `Bearer <token>`.
- `GET clients/list` возвращает `{"success": true, "obj": [{"email", "enable", "group", "comment", "traffic": {"lastOnline"}}]}`.
- `POST clients/bulkEnable` и `POST clients/bulkDisable` принимают тело `{"emails": ["..."]}`.

## Команды

| Команда | Что делает |
|---|---|
| `gatekeeper` или `gatekeeper serve` | страница и планировщик (так запускает systemd) |
| `gatekeeper set-password` | читает новый пароль из stdin (не короче 12 символов) и завершает все сессии |
| `gatekeeper tick` | один проход планировщика |
| `gatekeeper health` | состояние планировщика в JSON, код 1 при проблеме |
| `gatekeeper version` | номер версии |

Пути к настройкам и данным можно поменять переменными `GK_ETC` (по умолчанию `/etc/gatekeeper`) и `GK_VAR` (`/var/lib/gatekeeper`).

## Установка

Нужны Linux с systemd и nginx перед сервисом. Готовые архивы для amd64 и arm64 лежат в [выпусках](https://github.com/proskurnin/GateKeeper/releases):

```sh
V=v2.0.0 ARCH=amd64
curl -fLO https://github.com/proskurnin/GateKeeper/releases/download/$V/gatekeeper-$V-linux-$ARCH.tar.gz
tar xzf gatekeeper-$V-linux-$ARCH.tar.gz && cd gatekeeper-$V-linux-$ARCH
sudo sh deploy/install.sh
```

Или собрать из исходников (Go 1.26+):

```sh
git clone https://github.com/proskurnin/GateKeeper.git && cd GateKeeper
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o gatekeeper .
sudo sh deploy/install.sh
```

После первой установки:

```sh
sudoedit /etc/gatekeeper/settings.json            # см. settings.example.json
printf '%s\n' 'ПАРОЛЬ' | sudo /opt/gatekeeper/gatekeeper set-password
sudo chown root:gatekeeper /etc/gatekeeper/auth.json && sudo chmod 640 /etc/gatekeeper/auth.json
sudo chown -R gatekeeper: /var/lib/gatekeeper && sudo systemctl restart gatekeeper
```

Затем подключите в nginx `deploy/nginx-limits.conf` (в `conf.d`) и `deploy/nginx-location.conf` (внутри HTTPS-сервера). Путь в `location` должен совпадать с `base_path`.

Служба работает от отдельного пользователя `gatekeeper` с ограничениями systemd: файловая система только для чтения, кроме `/var/lib/gatekeeper`, без привилегий и capabilities.

### Обновление с версии 1.x (Python)

Файлы настроек и данных не изменились, миграция не нужна: расписания, ручные режимы, журнал, пароль и сессии остаются, входить заново не нужно. `deploy/install.sh` ставит бинарник, удаляет из `/opt/gatekeeper` файлы версии на Python и перезапускает службу. Мониторинг, который вызывал `app.py health`, нужно переключить на `gatekeeper health`: формат ответа тот же.

### settings.json

| Ключ | Что это |
|---|---|
| `listen`, `port` | где слушает сервис (по умолчанию `127.0.0.1:18790`) |
| `base_path` | путь страницы за nginx, например `/gatekeeper/`; к нему привязана cookie |
| `origin` | адрес сайта (`https://example.com`) для проверки заголовка Origin |
| `timezone` | часовой пояс расписаний |
| `api.base`, `api.token` | адрес API панели (без `/panel/api/`) и токен |
| `api.verify_tls` | проверять ли сертификат панели (для локальной панели обычно `false`) |
| `protected` | `prefixes`, `groups`, `emails` — учётные записи, которые не переключаются |
| `notice` | примечание внизу страницы (пусто — не показывается) |

Данные лежат в `/var/lib/gatekeeper`:
- `config.json` — расписания и ручные режимы;
- `state.json` — что применено;
- `events.jsonl` — журнал;
- `health.json` — состояние планировщика для `gatekeeper health`;
- `sessions.json` — сессии.

## Разработка

```sh
go test -race ./...     # логика расписаний, планировщик с поддельной панелью, HTTP, совместимость с файлами 1.x
go vet ./...
```

| Файл | Что в нём |
|---|---|
| `main.go` | команды и запуск сервера |
| `store.go` | настройки, JSON-файлы данных, журнал |
| `scheduler.go` | API панели, расчёт окон, проход планировщика, health |
| `server.go` | HTTP: страница, вход и сессии, API страницы |
| `index.html`, `app.js`, `app.css` | страница (встраивается в бинарник) |

## Выпуск новой версии

1. Поднять `Version` в `main.go`.
2. Добавить запись в начало `releases.json` (тест проверяет, что версии совпадают).
3. Поставить тег `vX.Y.Z`: GitHub Actions соберёт архивы для amd64 и arm64 и опубликует выпуск с заметками из `releases.json`.
4. На сервере: `sudo sh deploy/install.sh` из распакованного архива.

## Лицензия

Apache-2.0
