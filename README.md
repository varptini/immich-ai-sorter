# immich-ai-sorter

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8.svg)](go.mod)

Servicio en Go que revisa tus fotos de Immich vía API, las clasifica con un modelo de visión (API compatible con OpenAI) y mete memes, capturas, documentos y basura en álbumes por categoría (opcionalmente las archiva). **Nunca borra nada ni toca archivos en disco.**

> **English:** A tiny Go service that scans your Immich library via its API, classifies each photo with an OpenAI-compatible vision model, and files memes, screenshots, documents and junk into albums (optionally archiving them). It never deletes anything and never touches files on disk. Docker + single binary, state in bbolt.

## Arquitectura

`cmd/sorter` → `internal/sorter` (escaneo, pool de workers, aplicación por lotes) usando `internal/immich` (REST), `internal/vision` (chat/completions), `internal/store` (bbolt) y `internal/httpx` (reintentos con backoff exponencial en 429/5xx/red, respeta `Retry-After`).

- Categorías: `keep`, `meme`, `screenshot`, `document`, `trash`. Solo se actúa si la categoría está en `SORT_CATEGORIES` y `confidence >= CONFIDENCE_THRESHOLD`.
- `ARCHIVE_DETECTED=true` archiva `meme`, `screenshot` y `trash`; **nunca** `document`.
- Escaneo inicial completo; después, ciclos incrementales cada `SCAN_INTERVAL` con `createdAfter = last_scan_at - 1h`. `SCAN_INTERVAL=0` = una sola pasada.

## Seguridad ante fallos

- Un activo se guarda en `state.db` **solo después** de que el álbum/archivado en Immich tuvo éxito; si algo falla se reintenta en el siguiente ciclo (añadir a un álbum es idempotente: `duplicate` se ignora).
- Los fallos de clasificación no se guardan; un reinicio con `SCAN_FULL_ON_START=true` los recoge.
- `DRY_RUN=true` no modifica Immich ni escribe en `state.db`; así pasar a `false` no deja omisiones.
- Apagado ordenado con SIGINT/SIGTERM: se cancelan descargas/IA y se aplican los resultados ya clasificados (máx. 30 s).

## Inicio rápido

```sh
cp .env.example .env   # ya viene preconfigurado para OpenRouter (deepseek/deepseek-v4.1-flash); agrega IMMICH_API_KEY y AI_API_KEY, deja DRY_RUN=true al principio
docker compose up -d --build
docker compose logs -f
```
Cuando las clasificaciones del log sean correctas, pon `DRY_RUN=false` y reinicia. La API key de Immich necesita permisos de lectura de assets/álbumes, creación de álbumes y actualización de assets.

## Variables de entorno

| Variable | Por defecto | Descripción |
|---|---|---|
| `IMMICH_URL`, `IMMICH_API_KEY` | — (req.) | Servidor y clave de Immich |
| `AI_BASE_URL`, `AI_MODEL` | — (req.) | Base con `/v1` y modelo |
| `AI_API_KEY` | vacío | Se omite la cabecera si está vacío (Ollama) |
| `AI_TIMEOUT` | `45s` | Timeout por petición de IA |
| `ALBUM_PREFIX` | `IA - ` | Álbumes: Memes, Capturas, Basura, Documentos |
| `SORT_CATEGORIES` | `meme,screenshot,trash,document` | Categorías a clasificar en álbumes |
| `ARCHIVE_DETECTED` | `false` | Archivar meme/screenshot/trash |
| `CONFIDENCE_THRESHOLD` | `0.85` | Umbral 0..1 |
| `IMMICH_IMAGE_SIZE` | `preview` | `preview` o `thumbnail` |
| `WORKERS` | `3` | Concurrencia |
| `PAGE_SIZE` | `250` | 1..1000 |
| `SCAN_INTERVAL` | `15m` | `0` = una pasada |
| `SCAN_FULL_ON_START` | `true` | Escaneo completo al arrancar |
| `DRY_RUN` | `false` (`true` en `.env.example`) | Solo registrar |
| `DATA_DIR` | `/data` | Ubicación de `state.db` |

## Pruebas

```sh
go vet ./... && go test -race ./...
```

## Licencia

[MIT](LICENSE) © 2026 varptini
