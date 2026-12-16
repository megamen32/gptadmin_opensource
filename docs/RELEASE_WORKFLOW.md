# Процесс выпуска: интеграционная ветка, CI, CHANGELOG

## Ветки
- На следующий релиз есть ровно одна ветка `release/<VERSION>`, где `<VERSION>` — номер сборки из `VERSION` (например, `release/1249`). Перед созданием проверь `git ls-remote origin 'refs/heads/release/*'`. Вторую не создавай.
- Новая ветка создаётся от свежего `main`. Первым коммитом в `CHANGELOG.md` добавляется раздел `## [<версия>] — не выпущен`.
- Задача — короткая ветка от `release/<VERSION>`. PR направляй в `release/<VERSION>`.
- Вливай локально и пушь: `git checkout release/<VERSION> && git pull --ff-only && git merge --no-ff <ветка> && git push origin release/<VERSION>`. Пуш проходит через pre-push hook (`python3 .gitpublic/publish_hook.py install`). Hook проверяет запись в CHANGELOG и публикует очищенный снимок в одноимённую ветку публичного зеркала. GitHub сам отмечает PR влитым. Если влить через кнопку на GitHub, публикации и быстрого CI не будет.
- Когда релиз собран: PR `release/<VERSION>` → `main` и выпуск штатным путём (`.gitpublic/RELEASE.md`). Следующий релиз начинается с новой ветки.
- Прямо в `main` — только срочный hotfix выпущенной версии. После него влей `main` в текущую `release/<VERSION>`.

## CHANGELOG
- Каждый пуш в `release/<VERSION>` должен добавить хотя бы одну содержательную строку в невыпущенный раздел `CHANGELOG.md` (заголовок с «не выпущен» или `Unreleased`): что изменилось для пользователя, одной фразой. Проверка — `scripts/check_changelog_entry.py` в pre-push hook.
- `GPTADMIN_SKIP_CHANGELOG=1 git push …` — только для правок без пользовательского эффекта (CI, тесты, опечатки).

## Реестр выпуска
- Перед каждым пушем в существующую `release/<VERSION>` hook проверяет реестр `.agents/tasks/release-<VERSION>.md` командой `scripts/check_release_ledger.py`: у каждой строки ключ, статус из списка, доказательство с версией; ссылка на несуществующий ключ отклоняет пуш; `RUNNING` без обновления доказательства больше суток — предупреждение. `GPTADMIN_SKIP_CHANGELOG` эту проверку не отменяет.

## Публикация релиза и шлюз обновления
- «Publish verified Node and full release» одним запуском публикует и Node-релиз `node-v<VERSION>-<sha12>`, и полный релиз `v<VERSION>`; запуск привязан к одной попытке Public Product CI, отдельного режима «только кандидат» нет.
- Все пути читателя (обёртка сайта, `deploy/install.sh`, `install_win.ps1`, автообновление узла, `cli.py`) берут из `releases.atom` максимальный полный релиз «GPTAdmin v<N>». Шаг «без изменения latest» держит только бейдж GitHub: как только `v<N>` опубликован, читатели получают новую версию.
- Поэтому workflow выключен, пока строгое обновление с предыдущей версии не пройдёт на кандидате. Кандидат — полный прогон `public-ci.yml` вручную (`gh workflow run public-ci.yml --ref release/<VERSION>`), артефакт `gptadmin-node-linux-amd64-<sha>-<attempt>`. После шлюза: включить workflow (`gh workflow enable publish-node-release.yml`), слить `release/<VERSION>` → main, опубликовать main штатным путём.
- После первого Node-релиза версии любое изменение исходников узла на main требует поднять VERSION: workflow отвечает «Node package source changed after version … was released; bump VERSION».
- Тесты с unix-сокетами берут каталог через `shortSocketDir(t)`: на runner путь `t.TempDir()` длиннее 108 байт.

## Уровни Public Product CI
- **Быстрый** (пуш в `release/*` публичного зеркала): размер новых файлов, Go-тесты Linux (8 шардов), Python/CLI (6 шардов). Цель — около 3 минут. Остальные задания пропускаются, а `ci-gate` принимает только `skipped` для них.
- **Полный** (`main`, теги, ручной запуск): все задания, как раньше. Только он открывает публикацию релиза.
- Уровень определяет одно выражение в `.gitpublic/public/.github/workflows/public-ci.yml`. Перенос проверок между уровнями — только по решению владельца.

## Известные ловушки CI
- Тесты сами создают `.tmp/` под корнем: в свежем checkout этого каталога нет.
- На runner GitHub `/bin/echo` — uutils coreutils, он отказывает под чужим именем; заглушки в фикстурах — свои скрипты.
- Публикатор берёт политику публикации (`.gitpublic/ignore`, `replace`, `scan`) из основного checkout, если её нет в рабочей копии. Отставший основной checkout публикует лишнее: держи его на `origin/main`.
- PR в `release/<VERSION>` вливай локально и пушь: слияние кнопкой GitHub не запускает hook, и быстрый CI не получает снимок.
