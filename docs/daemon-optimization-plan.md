# Plan de Optimización para Ejecución Continua (Daemon)

> **Estado del documento:** Completado — Las 3 iteraciones (los 5 hallazgos) fueron implementadas y verificadas.  
> **Última actualización:** 2026-12-20

---

## 1. Línea Base y Telemetría Medida en Vivo

Medición tomada sobre la instancia en ejecución de `monitor.exe` (PID `28444`, ~43 minutos de uptime, `2,582` eventos históricos en `data/sismos_historicos.json` de `~784 KB`, y `185` celdas en `data/coordinator_state.json`):

| Métrica observada | Valor en reposo (sin SGC) | Valor acumulado / picos (~43 min) |
|---|---|---|
| CPU de `monitor.exe` | `~0.0s` | `174.4s` totales (`+12.7s` en un solo ciclo de SGC; `~98%` atribuible a `chromedp`) |
| Memoria (`monitor.exe`) | `~42 MB` WS / `~61 MB` PM | `~42–44 MB` WS en el proceso Go |
| Memoria (`chrome.exe` SGC) | `0 MB` | Picos de `~500–587 MB` RAM distribuidos en `10` procesos hijos/descendientes |
| Escrituras a disco | `0` | `3,660` operaciones de escritura (`~28–30 MB`) al arranque |
| Residuos temporales (`%TEMP%`) | — | `38–39` directorios huérfanos `chromedp-runner*` (`~124 MB`) |
| Suite base de pruebas (`go test ./...`) | — | 8/8 paquetes con pruebas aprobados (2 paquetes sin archivos de prueba: `internal/log`, `internal/models`) |

**Conclusión de diagnóstico:** El núcleo en Go es liviano en reposo, pero el comportamiento periódico (Chrome headless, tormentas de escritura al arranque/eventos, recálculos innecesarios y polling sin encabezados condicionales) impide que opere de forma óptima como daemon continuo.

---

## 2. Roadmap General e Índice de Iteraciones

| Iteración | Prioridad | Hallazgo | Archivos principales afectados | Estado |
|---|---|---|---|---|
| **Iteración 1** | **MEDIO** | TUI siempre activa, histórico duplicado sin techo y recálculo ansioso | `internal/tui/*`, `internal/alert/gap_analyzer.go`, `internal/config/config.go`, `cmd/monitor/main.go`, `cmd/monitor/coordinator.go` | `[x]` Completado |
| **Iteración 1** | **MENOR** | Higiene de red y cierre limpio | `internal/ingest/usgs.go`, `internal/ingest/fdsn.go`, `internal/ingest/emsc.go`, `internal/ingest/funvisis.go`, `internal/api/simulation.go`, `cmd/monitor/main.go` | `[x]` Completado |
| **Iteración 2** | **ALTO** | Tormenta de escrituras en `EmitGapSnapshot` | `cmd/monitor/coordinator.go`, `cmd/monitor/coordinator_state.go` | `[x]` Completado |
| **Iteración 2** | **MEDIO-ALTO** | `GapAnalyzer` reordena todo y escribe `784 KB` sin atomicidad | `internal/alert/gap_analyzer.go` | `[x]` Completado |
| **Iteración 3** | **CRÍTICO** | SGC levanta un Chrome headless completo cada 2 minutos | `internal/ingest/sgc.go`, `internal/ingest/sgc_parser.go`, `internal/ingest/sgc_breaker.go`, `go.mod`, `go.sum` | `[x]` Completado |

---

## 3. Detalle de Contexto de los 5 Hallazgos

### [CRÍTICO] SGC levanta un Chrome headless completo cada 2 minutos (`internal/ingest/sgc.go`)
- En vivo se observó el lanzamiento en frío de **10 procesos de `chrome.exe` (~500–587 MB de RAM)** que permanecen vivos más de 60 segundos, quemando **+12.7s de CPU dentro de `monitor.exe`** (más 12s+ en Chrome) en un único ciclo, lo cual representa cerca del **98% del CPU total** del proceso.
- Cuando se alcanza el timeout de 90s o al cancelar en Windows, `chromedp` no logra eliminar archivos bloqueados y deja carpetas `chromedp-runner*` acumulándose en `%TEMP%` (`38–39` carpetas, `~124 MB` observados).
- **Restricción de negocio:** El scraper de SGC debe permanecer activo (no eliminarse). En la Iteración 3 se investigará primero si el portal de SGC consume un endpoint JSON/API directo (cero Chrome); de requerir `chromedp`, se bloquearán tiles de Leaflet, imágenes, CSS y fuentes por CDP, se espaciará el intervalo (p. ej. 5 minutos), se reemplazará `time.NewTicker` por espera post-ejecución y se asegurará la limpieza de perfiles temporales.

### [ALTO] Tormenta de escrituras en `EmitGapSnapshot` (`cmd/monitor/coordinator.go`, `cmd/monitor/coordinator_state.go`)
- Por cada evento recibido, `EmitGapSnapshot` recorre las ~185 celdas e invoca `SetPrevState` incondicionalmente aunque `prev == ph.Phase`.
- Cada llamada a `SetPrevState` serializa todo `coordinator_state.json`, escribe un archivo `.tmp` y ejecuta un `os.Rename`, provocando las ~3,660 escrituras (~28–30 MB) medidas al iniciar.
- **Solución prevista (Iteración 2):** Marcar estado modificado únicamente cuando `prev != ph.Phase` y persistir una sola vez al finalizar el ciclo.

### [MEDIO-ALTO] `GapAnalyzer` reordena todo y escribe `784 KB` sin atomicidad (`internal/alert/gap_analyzer.go`)
- Cada `Add()` copia los 2,582 eventos, ejecuta `sort.Slice`, reconstruye `sismosMap` y `cellSismosMap` desde cero, y agenda un `os.WriteFile` directo sobre `data/sismos_historicos.json` (no atómico: un corte de energía puede corromper el archivo) con un debounce de solo `50 ms`.
- **Solución prevista (Iteración 2):** Actualización incremental de índices, debounce de 5–10s y escritura atómica (`.tmp` + `os.Rename`).

### [MEDIO] TUI siempre activa, histórico duplicado sin techo y recálculo ansioso (`internal/tui/*`, `cmd/monitor/main.go`)
- `tui.NewModel` lee por segunda vez `data/sismos_historicos.json` y mantiene una copia paralela completa en `Model.HistoricalSismos` que nunca se poda (fuga lenta de memoria en meses de ejecución).
- Cada `MsgSismo` vuelve a ordenar `HistoricalSismos` y recalcula `alert.ComputeProjections` de forma ansiosa, incluso cuando el usuario permanece en `ViewDashboard` o `ViewGemma`.
- No existe modo `--headless` / `--daemon` para ejecutar sin terminal ni ciclos de renderizado de Bubbletea.

### [MENOR] Higiene de red y cierre limpio (`internal/ingest/*`, `internal/api/simulation.go`, `cmd/monitor/main.go`)
- `usgs.go` descarga el GeoJSON global (`all_hour.geojson`) cada 30s sin headers condicionales (`ETag` / `If-Modified-Since`).
- Los 3 clientes FDSN (`fdsn.go`: RSBR, GEOFON y USGS FDSN) consultan una ventana completa de 24h en formato XML cada 60s.
- `emsc.go` reinicia `backoff` en cuanto el handshake tiene éxito (`line 81`); si el servidor cierra la conexión de inmediato tras conectar, no espera antes de reintentar ni aplica backoff exponencial.
- `funvisis.go` compila 5 expresiones regulares (`regexp.MustCompile`) dentro de `ParseHTML` y por cada fila en `parseRowData`.
- `main.go` invoca `cancel()` y termina de inmediato sin esperar (`sync.WaitGroup`) el flush del escritor de `GapAnalyzer`, el cierre del servidor HTTP ni la finalización ordenada de goroutines y Chrome.

---

## 4. Plan Detallado — Iteración 1 (`MEDIO` + `MENOR`)

### 1.1. Fuente única de verdad histórica en `GapAnalyzer`
- **Archivo:** `internal/alert/gap_analyzer.go`
- **Cambios:**
  - Exponer métodos de lectura seguros con `RLock()`:
    - `GetSismosSnapshot() []Sismo`: devuelve una copia independiente de `g.sismos`.
    - `Count() int`: devuelve `len(g.sismos)`.
- **Objetivo:** Eliminar la segunda lectura desde disco y evitar duplicar ~2,582+ structs `Sismo` en la memoria del modelo TUI.

### 1.2. TUI sin histórico duplicado, memoria acotada y proyecciones perezosas
- **Archivos:** `internal/tui/dashboard_types.go`, `internal/tui/dashboard.go`, `internal/tui/dashboard_views.go`, `internal/tui/predictive.go`, `internal/tui/dashboard_test.go`
- **Cambios:**
  - Definir interfaz mínima en el paquete consumidor (`internal/tui/dashboard_types.go`):
    ```go
    type HistoricalSource interface {
        GetSismosSnapshot() []alert.Sismo
        Count() int
    }
    ```
  - Extender `NewModel(updateChan <-chan tea.Msg, port string, opts ...ModelOption) Model` con la opción funcional `WithHistoricalSource(src HistoricalSource)`, manteniendo compatibilidad total con los callers y pruebas actuales.
    - Cuando `histSource != nil` (producción): omitir la lectura de `data/sismos_historicos.json`, no poblar `m.HistoricalSismos`, inicializar `m.projectionsDirty = true` y diferir `ComputeProjections` hasta que el usuario abra `ViewPredictive`.
    - Cuando `histSource == nil` (modo fallback / pruebas unitarias): conservar `m.HistoricalSismos`, aplicar poda de ventana de 2 años (`pruneHistoricalSismos`) para acotar el uso de memoria y evitar `sort.Slice` si el nuevo evento llega en orden cronológico.
  - Recálculo perezoso de proyecciones:
    - Al recibir `MsgSismo`: si `m.currentView == ViewPredictive`, ejecutar `m.refreshProjections(time.Now())`; en `ViewDashboard` o `ViewGemma`, solo marcar `m.projectionsDirty = true`.
    - Al cambiar hacia `ViewPredictive` (tecla `p` desde `ViewDashboard` o `ViewGemma`): si `m.projectionsDirty` es `true`, invocar `m.refreshProjections(time.Now())`.
    - En `renderPredictiveView()`: usar `m.historicalCount()` (consulta `histSource.Count()` cuando existe).
  - Reemplazar concatenación repetida de strings (`s += ...`) por `strings.Builder` en `View()` (`dashboard_views.go`) y `renderPredictiveView()` (`predictive.go`).
- **Pruebas (`internal/tui/dashboard_test.go`):**
  - Actualizar `MsgSismo updates cached projections` y `MsgSismo updates existing entry on duplicate ID and updates projections cache` al contrato perezoso (`projectionsDirty == true` en `ViewDashboard`, cálculo efectivo al cambiar con `p` a `ViewPredictive`).
  - Agregar pruebas para `WithHistoricalSource`, actualización inmediata estando ya en `ViewPredictive` y poda de eventos con antigüedad superior a 2 años en modo fallback.

### 1.3. Modo Headless / Daemon
- **Archivos:** `internal/config/config.go`, `internal/config/config_test.go`, `cmd/monitor/main.go`, `cmd/monitor/coordinator.go`, `cmd/monitor/coordinator_test.go`
- **Cambios:**
  - En `internal/config/config.go`: añadir el campo `Headless bool`, cargado desde `HEADLESS` o `DAEMON_MODE` mediante `strconv.ParseBool` (valor por defecto `false`).
  - En `cmd/monitor/main.go`:
    - Parsear los flags CLI `--headless` y `--daemon` mediante el paquete estándar `flag`; habilitar modo headless si cualquiera de los dos flags o `cfg.Headless` es `true`.
    - En modo headless: establecer `tuiChan = nil`, configurar `tuiLog` para escribir líneas con marca temporal mediante `log.Printf` (stdout/stderr), omitir `tea.NewProgram` y bloquear esperando `<-ctx.Done()`.
    - En modo TUI: pasar `tui.WithHistoricalSource(gapAnalyzer)` a `tui.NewModel` y enlazar la cancelación de `ctx.Done()` con `p.Quit()` para que `SIGINT`/`SIGTERM` cierren Bubbletea de forma limpia.
  - Proteger los envíos a `tuiChan` con `if tuiChan != nil` en `cmd/monitor/main.go` y `cmd/monitor/coordinator.go` (`sendTui`), evitando trabajo innecesario en modo headless.
- **Pruebas:**
  - `internal/config/config_test.go`: verificar parsing de `HEADLESS` y `DAEMON_MODE`.
  - `cmd/monitor/coordinator_test.go`: verificar que `Coordinator` opera sin fallos cuando `tuiChan == nil`.

### 1.4. USGS Conditional GET (`ETag` / `If-Modified-Since`)
- **Archivos:** `internal/ingest/usgs.go`, `internal/ingest/usgs_test.go`
- **Cambios:**
  - Añadir campos `etag string` y `lastModified string` protegidos por `c.mu` en `USGSClient`.
  - Enviar cabeceras `If-None-Match` y `If-Modified-Since` en `Fetch(ctx)` cuando existan valores almacenados.
  - Manejar `http.StatusNotModified` (`304`) retornando `nil, nil` sin descargar ni decodificar GeoJSON.
  - Actualizar `etag` y `lastModified` en respuestas `200 OK`; drenar cuerpos pequeños de error (`io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))`) antes de `Close()` para preservar la reutilización de conexiones HTTP keep-alive.
  - Emitir el log `"USGS client found ..."` únicamente cuando `len(newEvents) > 0` para evitar ~2,880 entradas de log y redibujados diarios sin eventos nuevos.
- **Pruebas (`internal/ingest/usgs_test.go`):**
  - Probar ciclo `200 OK` con `ETag`/`Last-Modified` seguido de validación de cabeceras enviadas y respuesta `304 Not Modified`.

### 1.5. FDSN: ventana deslizante post-arranque e intervalos escalonados
- **Archivos:** `internal/ingest/fdsn.go`, `internal/ingest/fdsn_test.go`, `cmd/monitor/main.go`
- **Cambios:**
  - Añadir en `FDSNClient`: `initialWindow` (`24 * time.Hour`), `steadyWindow` (`2 * time.Hour`), `bootstrapped bool` y `lastModified string`.
  - En la primera consulta exitosa (`!bootstrapped`), consultar `24h` para recuperar eventos recientes tras una caída; en consultas posteriores, consultar solo `2h` (reduce ~90% el tamaño de respuesta XML y aumenta las respuestas `204 No Content`).
  - Enviar `If-Modified-Since`, manejar `304 Not Modified`, drenar cuerpos pequeños de error antes de `Close()` y registrar log únicamente cuando `len(newEvents) > 0`.
  - Ajustar intervalos de polling en `cmd/monitor/main.go`:
    - `RSBR`: `60s -> 180s`
    - `GEOFON`: `60s -> 120s`
    - `USGS FDSN`: `60s -> 180s` (el feed GeoJSON de USGS ya consulta cada `30s`)
- **Pruebas (`internal/ingest/fdsn_test.go`):**
  - Verificar transición de parámetro `starttime` de `24h` a `2h` tras el primer fetch exitoso y manejo correcto de `304 Not Modified`.

### 1.6. EMSC: backoff real tras desconexión inmediata, dialer sin mutación global y cierre limpio
- **Archivos:** `internal/ingest/emsc.go`, `internal/ingest/emsc_test.go`
- **Cambios:**
  - Evitar mutar la variable global `websocket.DefaultDialer`: crear una copia local `dialer := *websocket.DefaultDialer; dialer.HandshakeTimeout = 10 * time.Second`.
  - Añadir `minStableDuration` (por defecto `30 * time.Second`). Registrar `connectedAt := time.Now()` tras establecer la conexión y reiniciar `backoff` únicamente cuando la conexión dure `>= minStableDuration`.
  - En `case err := <-errChan`: esperar `backoff` (interrumpible por `ctx.Done()`) y duplicar `backoff` hasta `maxBackoff` (`60s`), evitando bucles rápidos si el servidor cierra inmediatamente después del handshake.
  - Esperar ambas goroutines internas (ping y lector) con un `sync.WaitGroup` local antes de reconectar o salir.
- **Pruebas (`internal/ingest/emsc_test.go`):**
  - Mantener `TestEMSCReconnection` en verde y agregar `TestEMSCImmediateCloseAppliesExponentialBackoff`.

### 1.7. Funvisis: regex compilados a nivel paquete y logs silenciosos sin novedades
- **Archivo:** `internal/ingest/funvisis.go`
- **Cambios:**
  - Mover los 5 `regexp.MustCompile(...)` fuera de `ParseHTML` y `parseRowData` hacia variables de paquete (`reFunvisisTR`, `reFunvisisTD`, `reFunvisisTag`, `reFunvisisNonNumeric`, `reFunvisisFloat`).
  - Drenar cuerpo limitado en respuestas HTTP distintas de `200 OK` antes de `Close()`.
  - Registrar `"Funvisis scraper found ..."` únicamente cuando `len(newEvents) > 0`.

### 1.8. Apagado limpio (`signal.NotifyContext` + `sync.WaitGroup` + `SimulationServer`)
- **Archivos:** `internal/api/simulation.go`, `internal/api/simulation_test.go`, `cmd/monitor/main.go`
- **Cambios:**
  - En `internal/api/simulation.go`: esperar un canal `shutdownDone` antes de retornar de `Start(ctx)` para garantizar que `server.Shutdown` completó el drenado de conexiones activas.
  - En `cmd/monitor/main.go`:
    - Reemplazar `context.Background()` por `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)` combinado con cancelación explícita.
    - Registrar todas las goroutines de fondo (`deduplicator`, `notifier`, `gapAnalyzer` writer, pruner de `coordStateStore`, `fastPath`, `emscClient`, `funvisisScraper`, `sgcScraper`, `usgsClient`, `rsbrClient`, `geofonClient`, `usgsFDSNClient`, `simServer` y el bucle coordinador) en un `sync.WaitGroup`.
    - Al finalizar la TUI o recibir señal del sistema: llamar a `cancel()` y esperar `wg.Wait()` con un timeout acotado de `10s` para asegurar el flush de `data/sismos_historicos.json`, el cierre del servidor HTTP y la cancelación del contexto de Chrome/SGC.
- **Pruebas (`internal/api/simulation_test.go`):**
  - Agregar prueba que verifique que `SimulationServer.Start(ctx)` cierra limpiamente y retorna tras cancelar `ctx`.

### 1.9. Verificación y Criterios de Aceptación (Iteración 1)
- [x] `go test -count=1 ./...` aprobado en los 8 paquetes con pruebas sin errores.
- [ ] `go test -race ./...` pendiente en CI o entorno con `gcc` (este host Windows tiene `CGO_ENABLED=0` y no cuenta con compilador C instalado).
- [x] `go vet ./...` y compilación de `./cmd/monitor` (binario temporal en `%TEMP%`) aprobados sin advertencias.
- [x] Smoke test `--headless` en puerto `18089` (entorno temporal aislado): logs limpios por `stderr`, ausencia de TUI y `/health` respondió `200 OK` (`{"status":"ok"}`); el drenado de `SimulationServer` ante cancelación de contexto quedó cubierto por `TestSimulationServerGracefulShutdown` (quedando pendiente únicamente probar `Ctrl+C` interactivo en consola con `monitor.exe` en vivo).

### 1.10. Orden Sugerido de Implementación (Iteración 1)
1. `internal/ingest/funvisis.go`, `usgs.go`, `fdsn.go`, `emsc.go` + pruebas unitarias.
2. `internal/alert/gap_analyzer.go` (`GetSismosSnapshot`, `Count`) + `internal/tui/*` + pruebas.
3. `internal/config/config.go`, `internal/api/simulation.go`, `cmd/monitor/coordinator.go`, `cmd/monitor/main.go` + pruebas.
4. Suite completa `go test -race ./...` + `go vet ./...` + compilación + actualización de checkboxes en este documento.

---

## 5. Iteración 2 — Persistencia eficiente y atomicidad (`ALTO` + `MEDIO-ALTO`) — Completada

### 5.1. Eliminación de tormenta de escrituras en `CoordinatorStateStore` y `EmitGapSnapshot` (`ALTO`)
- **Archivos:** `cmd/monitor/coordinator_state.go`, `cmd/monitor/coordinator.go`, `cmd/monitor/coordinator_state_test.go`, `cmd/monitor/coordinator_test.go`
- **Cambios aplicados:**
  - `CoordinatorStateStore` mantiene el flag `dirty` y retiene `s.mu` durante la mutación y `saveLocked()`; los setters directos (`SetPrevState`, `SetCooldown`, `PruneNotified`) omiten escrituras cuando no hay cambios reales.
  - Se añadieron métodos diferidos (`SetPrevStateDeferred`, `SetCooldownDeferred`, `MarkNotifiedDeferred`) y `Flush()` con escritura atómica (`.tmp` + `Sync()` + `Close()` + `os.Rename`, eliminando el temporal en caso de error).
  - `EmitGapSnapshot` acumula los cambios por celda durante el recorrido y ejecuta un único `Flush()` al final del ciclo: **0 escrituras** si no cambió ninguna celda y **máximo 1 escritura atómica** por ciclo independientemente del número de celdas.

### 5.2. Indexación incremental, debounce coalescido y persistencia atómica en `GapAnalyzer` (`MEDIO-ALTO`)
- **Archivos:** `internal/alert/gap_analyzer.go`, `internal/alert/gap_analyzer_test.go`
- **Cambios aplicados:**
  - Persistencia desacoplada de `g.mu` mediante `saveMu` y `snapshotRealSismosLocked()`: el serializado JSON y la escritura atómica (`.tmp` + `Sync()` + `Close()` + `os.Rename`) no bloquean lecturas ni inserciones.
  - Debounce predeterminado aumentado de `50 ms` a `5s` (`defaultGapWriteDebounce`, configurable con `SetWriteDebounce` para pruebas) con `*time.Timer` reutilizable y drenado seguro de `saveChan` al cancelar contexto en `StartWriter`.
  - `cleanupOldSismosLocked` verifica el prefijo en O(1) y solo copia con `sort.Search` cuando expiran eventos mayores a 2 años.
  - `Add()` actualiza en sitio cuando el ID ya existe con misma fecha y celda, y usa inserción incremental O(1) cuando el evento nuevo llega en orden cronológico dentro de la ventana de 2 años; solo recurre a `rebuildIndexesLocked()` ante cambios de fecha/celda, llegadas fuera de orden o podas.

### 5.3. Verificación (Iteración 2)
- [x] `go test -count=1 ./...` aprobado en los 8 paquetes con pruebas (incluyendo nuevas pruebas para no-op writes, batch `Flush()`, debounce por defecto/flush al cancelar, guardado atómico sin `.tmp` residual e inserción/actualización incremental).
- [x] `go vet ./...` y compilación temporal de `./cmd/monitor` aprobados sin advertencias.
- [ ] `go test -race ./...` pendiente en CI o entorno con `gcc` (sin compilador C instalado en este host Windows).

---

## 6. Iteración 3 — SGC vía GeoJSON directo sin `chromedp` (`CRÍTICO`) — Completada

### 6.1. Endpoint oficial descubierto y verificado en vivo
- Analizando los bundles JS del visor `sgc.gov.co/sismos`, se localizó el feed GeoJSON público oficial: `https://archive.sgc.gov.co/feed/v1.0.1/summary/five_days_2.json`.
- Verificación en vivo (2026-12-20): `200 OK` (~146 KB, 133 eventos en 5 días, 11 dentro del bounding box de Venezuela), cabeceras `ETag` y `Last-Modified`, y soporte confirmado de Conditional GET (`If-None-Match` → `304 Not Modified`).
- **Esquema clave:** `geometry.coordinates` en este feed usa el orden **`[lat, lon, depth_km]`** (a diferencia de GeoJSON estándar `[lon, lat, depth]`).

### 6.2. Cambios aplicados
- **Archivos:** `internal/ingest/sgc_parser.go`, `internal/ingest/sgc.go`, `internal/ingest/sgc_breaker.go`, `internal/ingest/sgc_test.go`, `cmd/monitor/main.go`, `go.mod`, `go.sum`
- `sgc_parser.go`: eliminado el script DOM de `chromedp` e implementado `parseSGCFeedJSON`, que respeta `[lat, lon, depth_km]`, filtra por bounding box de Venezuela, refina `"Venezuela"` con `closerTowns`, parsea `utcTime` con fallback a `localTime` (COT, UTC-5) y preserva el prefijo de ID `"sgc-"`.
- `sgc.go`: reemplazado `chromedp` por cliente `net/http` puro con `ETag`/`If-None-Match` y `Last-Modified`/`If-Modified-Since` (`304 Not Modified`), espera post-ejecución con backoff exponencial (`2m` hasta `10m`), retención de deduplicación de `7` días (superior a la ventana de `5` días del feed) y logging únicamente cuando hay eventos nuevos.
- `sgc_breaker.go`: helpers renombrados a `*Locked` y sincronizados bajo `s.mu` (`recordFailureLocked`, `resetCircuitBreakerLocked`, `checkCircuitBreakerLocked`).
- `go.mod` / `go.sum`: `go mod tidy` eliminó `github.com/chromedp/chromedp` y sus 6 dependencias transitivas (`cdproto`, `sysutil`, `go-json-experiment/json`, `gobwas/httphead`, `gobwas/pool`, `gobwas/ws`).

### 6.3. Verificación (Iteración 3)
- [x] `go test -count=1 ./...` aprobado en los 8 paquetes con pruebas (incluyendo nuevas pruebas para parseo GeoJSON `[lat, lon, depth]`, `FeatureCollection` vacía, Conditional GET `304`, circuit breaker y retención de deduplicación de 7 días).
- [x] `go vet ./...` aprobado sin advertencias.
- [x] Build temporal de `./cmd/monitor`: `22.1 MB` frente a `24.7 MB` del `monitor.exe` anterior (-2.6 MB, sin lanzamiento de procesos `chrome.exe` ni acumulación de `chromedp-runner*` en `%TEMP%`).
- [ ] `go test -race ./...` pendiente en CI o entorno con `gcc` (sin compilador C instalado en este host Windows).
