# Changelog

## Unreleased

- **`MAX_ASSETS_PER_DAY`**: tope diario persistente (en `state.db`, se reinicia al cambiar la fecha); al alcanzarlo los escaneos se omiten hasta el día siguiente.

- **Cadena de proveedores de IA por prioridad** (`AI_FALLBACK_1..9_BASE_URL/_API_KEY/_MODEL/_NAME`): intenta el proveedor principal y cae automáticamente al siguiente ante cuota agotada (429/402), auth (401/403), 5xx, timeout o respuesta inválida. Un proveedor fallido queda en cooldown 10 min; cada proveedor usa un solo intento (sin reintentos lentos) para que el fallback sea inmediato.

- **`CATEGORY_ALBUMS`** (`categoria=Album,...`): nombres de álbum por categoría para reutilizar álbumes existentes; `ALBUM_PREFIX=none` desactiva el prefijo.
- **`MAX_ASSETS`**: tope aproximado de assets por escaneo para pruebas seguras con `DRY_RUN=true`; un escaneo parcial nunca avanza el checkpoint ni marca el full scan como completo.

## 0.2.1

- **`AI_TEMPERATURE`**: temperatura configurable (`0` por defecto); `off` omite el campo del payload para modelos razonadores que lo rechazan.
- **`confidence` como string**: el parser acepta `"confidence":"0.87"` además del número.
- **Releases automáticos** (`.github/workflows/release.yml` + `.goreleaser.yaml`):
  - binarios Linux/macOS/Windows amd64+arm64 y checksums adjuntos al release de GitHub en cada tag `v*`.
  - imagen Docker multi-arch (`linux/amd64`, `linux/arm64`) publicada en `ghcr.io/varptini/immich-ai-sorter`.

## 0.2.0

- **CI con GitHub Actions** (`.github/workflows/ci.yml`): `gofmt`, `go vet`, `go test -race`, `go build` y build de la imagen Docker.
- **Servidor de salud y métricas** (`internal/health`, `HEALTH_ADDR` por defecto `:8080`):
  - `GET /healthz` con estado del último escaneo y totales.
  - `GET /metrics` en formato Prometheus (`sorter_last_scan_timestamp_seconds`, `sorter_assets_classified_total`, `sorter_assets_failed_total`, `sorter_assets_actioned_total`, ...).
  - Dockerfile: `EXPOSE 8080` y `HEALTHCHECK` contra `/healthz`; compose publica `8089:8080`.
- **Reproceso al cambiar modelo o prompt** (`RECLASSIFY_ON_MODEL_CHANGE=true`): cada `Record` guarda `model` y `promptHash`; si el modelo o el prompt activos no coinciden, se fuerza un rescan completo y se re-clasifican los assets.
- **Reporte de dry-run**: con `DRY_RUN=true` se escribe un CSV (`DRY_RUN_REPORT` o `$DATA_DIR/dryrun.csv`) con `assetId,category,confidence,reason,action`.
- **Umbrales por categoría** (`CONFIDENCE_CATEGORIES="trash=0.95,screenshot=0.7"`): sustituyen a `CONFIDENCE_THRESHOLD` para las categorías indicadas.
- **Categorías personalizadas** (`CUSTOM_CATEGORIES="id=Album|descripción; ..."`): se inyectan en el prompt del modelo, se validan en `SORT_CATEGORIES` y se archivan en `ALBUM_PREFIX + Album`.

## 0.1.2
- **Configuración predeterminada para OpenRouter y `deepseek/deepseek-v4.1-flash` (`internal/vision`, `.env.example`, `README.md`)**:
  - *Problema / Necesidad:* Con modelos híbridos de razonamiento como `deepseek/deepseek-v4.1-flash` (que soporta entrada de imagen en OpenRouter), los tokens de pensamiento comparten el presupuesto de `max_tokens`, por lo que un límite de 400 puede truncar la respuesta dejando `content` vacío.
  - *Solución:* Se amplió `max_tokens` a `2048`, se detecta explícitamente `finish_reason=length` cuando `content` llega vacío, y se preconfiguraron `.env.example` y `README.md` con `AI_BASE_URL=https://openrouter.ai/api/v1` y `AI_MODEL=deepseek/deepseek-v4.1-flash`.

## 0.1.1

Correcciones tras auditoría de código y seguridad:

### Configuración (`internal/config`)
- **Validación de `CONFIDENCE_THRESHOLD` frente a `NaN` / `±Inf`**:
  - *Problema:* Valores como `NaN` superaban la validación `[0,1]`.
  - *Causa raíz:* En punto flotante IEEE-754 toda comparación con `NaN` evalúa a `false`, por lo que `< 0 || > 1` no lo rechazaba.
  - *Solución:* Se añadieron comprobaciones explícitas con `math.IsNaN` y `math.IsInf` antes de validar el rango.
- **Validación de `AI_TIMEOUT > 0`**:
  - *Problema:* Un valor `<= 0` se aceptaba en la carga de configuración.
  - *Causa raíz:* Faltaba validar `c.AITimeout <= 0` tras parsear la duración.
  - *Solución:* Se exige `AI_TIMEOUT > 0` devolviendo error explícito en `Load`.
- **Categorías duplicadas o desconocidas en `SORT_CATEGORIES`**:
  - *Problema:* Las categorías desconocidas se añadían al slice aunque hubiera error y los duplicados no se eliminaban.
  - *Causa raíz:* Se ejecutaba `append` incondicional sin mapa de deduplicación.
  - *Solución:* Solo se añaden categorías válidas en `sortable` y se deduplican preservando el orden.
- **Comentario de `getenvDefault`**:
  - *Problema:* La documentación afirmaba erróneamente que se respetaban valores vacíos explícitos.
  - *Causa raíz:* `getenvDefault` hace fallback a `def` cuando está vacío y su diferencia real frente a `str` es conservar espacios iniciales/finales (p. ej. `"IA - "`).
  - *Solución:* Se corrigió el comentario doc para describir con precisión ese comportamiento.

### Cliente HTTP con reintentos (`internal/httpx`)
- **Cierre garantizado de `resp.Body` ante cancelación o error**:
  - *Problema:* Podían quedar cuerpos HTTP abiertos si `c.Do` devolvía `(resp, err)` o un estado reintentable con el contexto ya cancelado.
  - *Causa raíz:* El retorno temprano por `!retryable || ctx.Err() != nil` devolvía `resp` sin cerrar `resp.Body` cuando no correspondía entregarlo al llamador.
  - *Solución:* Se cierra `resp.Body` explícitamente siempre que `resp != nil && resp.Body != nil` en rutas de error o de estado reintentable bajo cancelación.
- **Soporte de fecha HTTP en `Retry-After` y temporizador cancelable**:
  - *Problema:* Solo se interpretaba `Retry-After` numérico y `time.After` retenía timers activos hasta 30 s tras cancelar el contexto.
  - *Causa raíz:* Faltaba fallback con `http.ParseTime` y cancelación explícita del timer.
  - *Solución:* Se usa `http.ParseTime` como respaldo (acotado a `>= 0`) y `time.NewTimer` con `timer.Stop()` en `<-ctx.Done()`.

### Cliente de Immich (`internal/immich`)
- **Errores HTTP tipados (`StatusError`)**:
  - *Problema:* Los llamadores no podían distinguir códigos HTTP como 404/400 sin parsear texto de error.
  - *Causa raíz:* `do` devolvía un `fmt.Errorf` plano en respuestas no-2xx.
  - *Solución:* Se exportó `StatusError` (`StatusCode`, `Method`, `Path`, `Body`) para inspeccionarlo mediante `errors.As`.
- **Normalización de parámetros MIME en `Thumbnail`**:
  - *Problema:* Cabeceras como `image/jpeg; charset=utf-8` conservaban parámetros al enviarse en data URLs, y `; charset=utf-8` impedía el fallback.
  - *Causa raíz:* `resp.Header.Get("Content-Type")` se usaba sin recortar parámetros tras `;`.
  - *Solución:* Se recorta con `strings.Cut(..., ";")` y `strings.TrimSpace` antes de recurrir a `http.DetectContentType`.

### Cliente de visión (`internal/vision`)
- **Aumento de `max_tokens` y fallback automático de `response_format`**:
  - *Problema:* Algunas respuestas podían truncarse con `max_tokens: 200` y servidores/proxies estrictos (Ollama/vLLM) fallan con HTTP 400/422 si no soportan `response_format`.
  - *Causa raíz:* `max_tokens` era ajustado y `response_format` se enviaba de forma incondicional.
  - *Solución:* Se subió `max_tokens` a `400` y se añadió `noResponseFormat` (`atomic.Bool`) para reintentar una vez sin `response_format` ante 400/422 que lo mencionen y recordarlo en peticiones posteriores.
- **Extractor JSON balanceado y rechazo de `NaN`/`±Inf`**:
  - *Problema:* Varios objetos JSON en la respuesta o llaves `{}` en prosa/cadenas rompían el recorte ingenuo `Index("{" )`..`LastIndex("}")`.
  - *Causa raíz:* El recorte abarcaba desde la primera `{` hasta la última `}` sin rastrear profundidad ni literales de cadena/escapes.
  - *Solución:* Se reemplazó por un escáner de llaves balanceadas que respeta cadenas JSON y escapes `\"`/`\\`, además de rechazar `NaN`/`±Inf` en `Confidence`.

### Orquestador (`internal/sorter`)
- **Preservación del checkpoint ante fallos parciales**:
  - *Problema:* Un fallo transitorio marcaba `full_scan_completed=true` y avanzaba `last_scan_at`, dejando activos sin reintentar hasta un reinicio manual completo.
  - *Causa raíz:* `Scan` guardaba `metaLastScan` y `metaFullScan` aunque `failed > 0`.
  - *Solución:* Solo se actualiza el checkpoint cuando `failed == 0`; si `failed > 0` se registra advertencia para reintentar en el siguiente ciclo.
- **Protección contra paginación estancada**:
  - *Problema:* Un `nextPage <= page` repetido causaba un bucle infinito en `Scan`.
  - *Causa raíz:* No se verificaba que el número de página siguiente avanzara estrictamente.
  - *Solución:* `Scan` valida `nextPage > page` y devuelve error si no avanza.
- **Recuperación de caché obsoleta de álbumes**:
  - *Problema:* Si un álbum cacheado en `s.albums` se eliminaba en Immich, `AddToAlbum` seguía fallando con 404/400.
  - *Causa raíz:* `s.albums` no se invalidaba ni recreaba al fallar `AddToAlbum`.
  - *Solución:* Ante fallo de `AddToAlbum` se invalida la entrada en `s.albums` y, si es `immich.StatusError` 404 o 400, se reejecuta `EnsureAlbum` y se reintenta una vez.
- **Cota en `s.seen`, filtro de `Visibility` y timer en `Run`**:
  - *Problema:* En `DRY_RUN` prolongado `s.seen` crecía sin límite, activos con `visibility` distinta de `"timeline"` no se filtraban en `processPage`, y `Run` usaba `time.After`.
  - *Causa raíz:* Faltaba límite en `s.seen`, comprobación de `a.Visibility` y detención explícita del timer al cancelar.
  - *Solución:* Se reinicia `s.seen` al alcanzar `100000` entradas, se omiten activos con `a.Visibility != "" && a.Visibility != "timeline"`, y se usa `time.NewTimer` con `timer.Stop()`.

### Contenedor (`Dockerfile`)
- **Healthcheck del contenedor**:
  - *Problema:* El contenedor carecía de sonda `HEALTHCHECK`.
  - *Causa raíz:* No estaba declarada en `Dockerfile`.
  - *Solución:* Se añadió `HEALTHCHECK --interval=60s --timeout=5s --retries=3 CMD pidof sorter >/dev/null || exit 1`.

## 0.1.0
- Versión inicial: escaneo de Immich, clasificación con API de visión compatible con OpenAI, álbumes por categoría, archivado opcional, estado en bbolt, modo DRY_RUN.
