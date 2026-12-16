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

## Уровни Public Product CI
- **Быстрый** (пуш в `release/*` публичного зеркала): размер новых файлов, Go-тесты Linux (8 шардов), Python/CLI (6 шардов). Цель — около 3 минут. Остальные задания пропускаются, а `ci-gate` принимает только `skipped` для них.
- **Полный** (`main`, теги, ручной запуск): все задания, как раньше. Только он открывает публикацию релиза.
- Уровень определяет одно выражение в `.gitpublic/public/.github/workflows/public-ci.yml`. Перенос проверок между уровнями — только по решению владельца.
