<div align="center">

<img src="./7dc2c390-d955-48e9-a47f-edfb4e712195.png" alt="Graft" width="200" />

[English](README.en.md) · **Українська** · [CLI](#cli) · [MCP](#mcp-сервер) · [Changelog](CHANGELOG.md)

</div>

# Graft

Graft будує локальну карту кодової бази для Claude Code, Cursor, Codex, Gemini та інших агентів. Знаходьте визначення, виклики й залежності без читання цілих файлів.

**Підтримувані мови** — Go, Python, TypeScript / JavaScript, Java, Rust, PostgreSQL, SQL Server (T-SQL), C, C++.

## Встановлення і швидкий старт

Вимоги: **Go 1.27 або новіший** і робочий C-тулчейн, бо прив'язки Tree-sitter використовують cgo. Переконайтеся, що `$(go env GOPATH)/bin` є у вашому `PATH`. Node.js не потрібен.

```bash
go install github.com/h0rn3t/Graft/cmd/graft@latest
graft init --dry-run
graft init
graft map
```

`graft init` питає, яких агентів підключити, будує локальний граф і додає інструкції для вибраних агентів, запис MCP, хуки та statusline там, де це підтримується. API-ключ не потрібен.

```bash
graft init --list-agents     # список агентів
graft init --no-global       # пропустити користувацьку конфігурацію агентів
graft build                  # побудувати граф і картки для кожного файлу
graft uninstall              # переглянути, що буде видалено
```

`graft build` записує `graft/` і додає його в `.gitignore`. Його можна будь-коли видалити й перегенерувати. Команди-запити перед відповіддю оновлюють структурний граф відносно робочого дерева, тож незакомічені правки теж враховуються.

## CLI

| Для чого | CLI | MCP |
|---|---|---|
| Карта репозиторію | `graft map` | `graft_repo_map` |
| Пошук за описом задачі | `graft ask "refresh graph" --source` | `graft_find_code` |
| Код за назвою символу | `graft read Handler` | `graft_read_symbol` |
| Сигнатури у файлі | `graft skeleton main.go` | `graft_file_api` |
| Хто викликає символ | `graft callers Handler` | `graft_trace_calls` |
| Усі збіги за шаблоном | `graft grep "TODO"` | `graft_find_all` |
| Перевірка актуальності графа | `graft check` | `graft_check_freshness` |

```bash
graft ask "refresh graph" --source --intent edit  # основний код плюс прямі виклики, залежності й тести
graft read Handler --callees auto                 # none, signatures, auto, source
graft read Handler --also Validate                # спільний бюджет для пов'язаних визначень
graft read http.Client.Do                         # код імпортованого пакета Go, потрібна команда go
graft skeleton main.go --compact                  # сигнатури й діапазони рядків
graft callers Handler --depth all                 # транзитивні залежності
graft blast --base origin/main                    # порівняти merge base з HEAD, як це робить перевірка PR
graft help read
```

### MCP-сервер

`graft init` реєструє MCP-сервер у сумісних агентах. Для запуску через stdio використовуйте `graft mcp`.

**`graft_read_symbol`**

```json
{"symbol": "Handler", "include_callees": "auto", "history": "new"}
```

[Історія читань](benchmarks/README.md#reusing-exact-reads) · [Параметри CLI та MCP](benchmarks/README.md#choosing-a-request)

<details>
<summary>Порівняння роботи агента з Graft і без нього</summary>

<img src="assets/graft-comparison-demo.gif" alt="Порівняння роботи агента з graft і без нього" width="820"/>

</details>

## Бенчмарк

### Claude Code з Graft і без нього

144 сесії Claude Haiku 5.5 на збірці перед випуском graft 0.10.0, 28.12.2026: по 8 запитань про [PocketBase](https://github.com/pocketbase/pocketbase), [pgx](https://github.com/jackc/pgx) і Go-код самого Graft, по 3 повтори. В обох варіантах shell вимкнено.

| Середнє на завдання | Без Graft | З Graft | Економія |
|---|---:|---:|---:|
| Вартість, $ | 0.0044 | **0.0030** | **32%** |
| Токени (з читанням кешу) | 59,533 | **40,519** | **32%** |
| Виклики інструментів | 5.2 | **2.4** | **53%** |
| Час, с | 12.3 | **8.9** | **28%** |
| Правильні відповіді | 69 / 72 | 72 / 72 | — |

На pgx, який не використовували під час налаштування, виграш менший: Graft дешевший на 18%, швидший на 22% і витрачає на 7% менше токенів. Усі три помилки без Graft — на одному запитанні щодо pgx. [Методика та сирі дані](benchmarks/2026-12-28-haiku55-go-inline-source/report.md).

### MCP replay

[Методика MCP replay](benchmarks/README.md#separating-response-size-from-call-count) · 10 сценаріїв

| Режим | Токени | Виклики |
|---|---:|---:|
| За замовчуванням | 14,990 | 11 |
| `--compact` | 8,761 | 11 |
| `--batch-known` | 12,533 | 10 |
| `--compact --batch-known` | 7,868 | 10 |

[Повна документація · v0.8.3](https://github.com/h0rn3t/graft/blob/v0.8.3/README.md#зміст) · [English](README.en.md#contents) · [CLI reference](docs/cli-contract.json) · [Graph quality](docs/graph-quality.md) · [MIT](LICENSE)
