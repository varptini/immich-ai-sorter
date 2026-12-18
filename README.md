# immich-ai-sorter

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8.svg)](go.mod)
[![CI](https://github.com/varptini/immich-ai-sorter/actions/workflows/ci.yml/badge.svg)](https://github.com/varptini/immich-ai-sorter/actions/workflows/ci.yml)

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
| `AI_FALLBACK_N_BASE_URL/_API_KEY/_MODEL/_NAME` | — | Cadena de proveedores por prioridad (N=1..9): si el actual falla por cuota, auth, 5xx o timeout, pasa al siguiente; el que falló queda en pausa 10 min |
| `AI_TEMPERATURE` | `0` | Temperatura de muestreo; `off` omite el campo (modelos razonadores) |
| `ALBUM_PREFIX` | `IA - ` | Álbumes: Memes, Capturas, Basura, Documentos. `none` = sin prefijo |
| `CATEGORY_ALBUMS` | — | Nombres de álbum por categoría, p. ej. `screenshot=Capturas de pantalla,meme=Memes` |
| `SORT_CATEGORIES` | `meme,screenshot,trash,document` | Categorías a clasificar en álbumes |
| `ARCHIVE_DETECTED` | `false` | Archivar meme/screenshot/trash |
| `CONFIDENCE_THRESHOLD` | `0.85` | Umbral 0..1 |
| `IMMICH_IMAGE_SIZE` | `preview` | `preview` o `thumbnail` |
| `WORKERS` | `3` | Concurrencia |
| `PAGE_SIZE` | `250` | 1..1000 |
| `MAX_ASSETS` | `0` | Tope aproximado de assets por escaneo (0 = sin límite). Un escaneo parcial no avanza el checkpoint |
| `MAX_ASSETS_PER_DAY` | `0` | Tope diario de assets procesados (0 = sin límite). El contador se guarda en `state.db` y se reinicia cada día |
| `SCAN_INTERVAL` | `15m` | `0` = una pasada |
| `SCAN_FULL_ON_START` | `true` | Escaneo completo al arrancar |
| `DRY_RUN` | `false` (`true` en `.env.example`) | Solo registrar (y escribir el CSV de `DRY_RUN_REPORT`) |
| `DRY_RUN_REPORT` | `$DATA_DIR/dryrun.csv` | CSV con `assetId,category,confidence,reason,action` en dry-run |
| `RECLASSIFY_ON_MODEL_CHANGE` | `false` | Si el modelo o el prompt cambian, reprocesa todo (rescan completo) |
| `CONFIDENCE_CATEGORIES` | — | Umbrales por categoría, p. ej. `trash=0.95,screenshot=0.7` |
| `CUSTOM_CATEGORIES` | — | Categorías propias: `id=Album\|descripción; ...` |
| `HEALTH_ADDR` | `:8080` | Servidor HTTP para `/healthz` y `/metrics` (`off` lo desactiva) |
| `DATA_DIR` | `/data` | Ubicación de `state.db` |

### Categorías personalizadas

```sh
CUSTOM_CATEGORIES="recibo=Recibos|facturas, tickets o comprobantes de pago; paisaje=Paisajes|fotos de paisajes y naturaleza"
```

Cada categoría nueva se agrega al prompt del modelo y a `SORT_CATEGORIES` por defecto; los assets que el modelo
clasifique con esa etiqueta se archivan en `ALBUM_PREFIX + Album` (p. ej. `IA - Recibos`). `keep`, `meme`,
`screenshot`, `document` y `trash` están reservadas.

### Monitoreo

Con `HEALTH_ADDR=:8080` (el `docker-compose.yml` publica `8089:8080`) el servicio expone:

- `GET /healthz` → JSON con el estado del último escaneo (inicio/fin, clasificados, fallidos, último error y totales).
- `GET /metrics` → formato Prometheus: `sorter_last_scan_timestamp_seconds`, `sorter_assets_classified_total`, `sorter_assets_failed_total`, `sorter_assets_actioned_total`, `sorter_scan_in_progress`, `sorter_dry_run`.

Útil para Uptime Kuma, NetPulse o cualquier dashboard.

## Instalación con binario (releases)

Cada tag `v*` publica binarios para Linux/macOS/Windows (amd64 y arm64) en
[Releases](https://github.com/varptini/immich-ai-sorter/releases) y la imagen Docker multi-arch
en GitHub Container Registry:

```sh
docker run -d --name immich-ai-sorter --env-file .env -v sorter-data:/data \
  -p 8089:8080 ghcr.io/varptini/immich-ai-sorter:latest
```

## Pruebas

```sh
go vet ./... && go test -race ./...
```

## Licencia

[MIT](LICENSE) © 2026 varptini
