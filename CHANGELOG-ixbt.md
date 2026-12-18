# ixbtcom/imagor — отличия от upstream

База: официальный release upstream `v1.10.8` (`7ecaeb0`). Ниже перечислена сохраняемая дельта форка поверх `v1.10.8`.

Источник правды - `glab.ixbt.site/services/imagor` (ветка `master`); GitHub `ixbtcom/imagor` - push-зеркало. Порядок ведения форков: `services/deploy`, `docs/runbooks/forks.md`.

## Сохраняемая дельта форка

- **Сохранение в S3 и отсутствие лишней копии в RAM:** `Put` передаёт тело через `Blob.NewReadSeeker()`, чтобы AWS SDK мог вычислять подпись при HTTP и перематывать поток при временной ошибке HTTPS; для original неизвестного размера длина вычисляется через `Seek(0, io.SeekEnd)` и поток перематывается в начало без буферизации целиком в RAM. Нативное поведение `#906`/`#916` (без `Delete` при ошибке записи, `imagorpath.ConfineJoin`) сохранено.
- **Публичные S3-источники без подписи:** `S3_LOADER_ANONYMOUS` (по умолчанию выключен) отключает глобальные и loader-specific credentials только для S3 Loader, включая S3 Router. Original/Result Storage сохраняют свои подписанные запросы; явно заданные credentials отдельного bucket в YAML маршрутизатора имеют приоритет.
- **HTTP URL в native S3 Router:** захваченный путь объекта декодируется через `url.PathUnescape` ровно один раз. Source identity и result key не меняются; bare S3 keys сохраняют literal percent (`%20`, `%2520`, Unicode и `+` не путаются).
- **S3 result prefix:** выбор bucket из `SourceImageKeyFromContext` применяется только в режиме wildcard `*`; фиксированный result bucket проверяет prefix ключа результата, а не URL оригинала.
- **Сохранённый MD5 (`Stat.ContentMD5`):** `S3Storage` извлекает hex MD5 из односоставного `ETag` в `Get` и `Stat`. `FileStorage` хеширует тело при записи поверх нативного атомарного `Put` (`#905`), записывает `user.imagor.md5 = <md5>:<размер>` через `Fsetxattr` на открытом дескрипторе после `w.Sync()` и до `w.Close()`, проверяет совпадение размера при `Get` и лениво дописывает атрибут для старых файлов через открытый fd.
- **Вложенные `path:` и `image()` при ограниченной конкурентности:** `nestedGroup` изолирует вложенный `singleflight` при активном `sema`, не давая вложенной задаче ждать обычную операцию в очереди на слот родителя; регрессионный тест `TestImageFilterThreeNestedLayers` проверяет рендеринг трёх последовательных `image()`.
- **Однократное сохранение оригинала:** `saveGroup` объединяет конкурентные сохранения оригинала по `storageKey`, исключая параллельную запись разными вариантами одного исходника.
- **Постоянные ошибки источника → HTTP 404:** `isPermanentSourceError` переводит терминальные ошибки origin (`tls.CertificateVerificationError`, `x509.*`, `net.DNSError.IsNotFound`) в `404 Not Found` вместо `500`.
- **Строгое декодирование (`FailOnError`) поверх `#913` и `#925`:** `loadFailOn` использует `vips.FailOnError` (для `BMP` остаётся `vips.FailOnNone`) вместо upstream `vips.FailOnTruncated`. На libvips 8.18.8 `FailOnTruncated` пропускает ошибки целостности PNG вроде `IDAT: CRC error`, тогда как `FailOnError` отклоняет и обрыв потока, и ошибки декодера (включая путь прямого JPEG DCT shrink-on-load `newJpegThumbnail` из `#925`), не превращая безобидные предупреждения libjpeg (`extraneous bytes before marker`) в ошибки.
- **HTTP 424 для ошибок источника и `seekstream.Err()`:** `AsyncReadSeeker.Err()` фиксирует как ошибку чтения, так и чистый EOF раньше заявленного размера; `Process` проверяет `srcReads.err()` централизованно в `defer` через `sourceDependencyError` (включая прямой декодер BMP из `#926`, где `loadImageFromBMPBlob` также использует `newSourceReaderFromBlob` и `trackSourceRead`), возвращая `424 Failed Dependency` для ошибок чтения и обрывов (`read error`, `premature end of jpeg image`, включая усечённые файлы в `TestProcessSourceTruncatedImage`), тогда как детерминированные ошибки обработки libvips остаются `406`.
- **Код ответа по тайм-ауту:** `IMAGOR_TIMEOUT_STATUS_CODE` (по умолчанию `408`) позволяет настраивать HTTP-статус истечения общего тайм-аута запроса (например, `424` для переключения на следующую роль за nginx).
- **ETag по содержимому:** `IMAGOR_CONTENT_ETAG` (по умолчанию выключен) задаёт сильный `ETag: "<md5 тела>-<формат>"` (с использованием `Stat.ContentMD5` при наличии, безопасно возвращая `""` при `err != nil || reader == nil`) и отвечает `304` на `If-None-Match`; `Last-Modified` берётся из времени записи результата (`Stat.ModifiedTime`) или времени генерации, ограничен `now` с точностью до секунды.
- **Обрезка анимации без увеличения:** `animatedThumbnailWithCrop` ограничивает размер извлекаемой области текущими размерами кадра (`min(w, img.Width())`, `min(h, img.PageHeight())`), предотвращая `extract_area: bad extract area` при `no_upscale()`.
- **Защитные nil-reader проверки:** `ServeHTTP` (обычный путь), `handlePostRequest` (обычный путь) и `writeBody` проверяют `err != nil` и `reader == nil` от `NewReader()`, возвращая `500` вместо паники.
- **Privacy-safe диагностика HTTP Loader:** `HTTP_LOADER_DIAGNOSTIC` (`-http-loader-diagnostic`, по умолчанию `false`) включает структурное логирование `http-loader-source` только с категорией ошибки (`http_status` 5xx, `timeout`, `canceled`, `transport_error`) и allowlisted `initial_source` (`www.ixbt.com` / `other`) без URL, адресов, заголовков и текста ошибок; адаптировано к `h.client.Do(req)` из `#923`.
- **CI форка:** `.gitlab-ci.yml` (только в форке) - `go build` и `go test ./...` в `imagor-base:*-dev` на merge request, `master` и тегах `*-ixbtN`; upstream-пайплайны `.github/workflows` в glab не запускаются.

## Поглощено upstream (`v1.10.1..v1.10.8`)

Следующие прежние патчи форка полностью заменены или интегрированы в upstream и удалены из дельты:

- **`#890`, `#891`, `#899` (`v1.10.5`–`v1.10.6`):** `blob.isResult` и переоткрытие результата из `suppress` собственным запросом follower'а (`loadResult(..., checkSource)`), а также проверки `reader == nil` на ветке `raw-on-error`.
- **`#905`, `#906` (`v1.10.6`):** атомарная запись `FileStorage` через временный файл (`createTemp`, `linkIntoPlace`, `renameFile`, проверка `n != size`) и отказ от удаления объекта в `S3Storage` при ошибке сохранения.
- **`#913` (`v1.10.7`):** переход на `vips818`, `vips.FailOn`, `loadFailOn(blob)` и request-local трекер чтения `contextSourceRead` (в форке расширено до `vips.FailOnError`, `sourceErrorReporter`/`seekstream.Err()` и статуса `424`).
