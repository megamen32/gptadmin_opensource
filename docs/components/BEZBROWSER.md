# BezBrowser

[Preferred provider setup and caller-visible discovery](PREFERRED_SLOTS.md)

**Назначение:** подключить браузерное расширение к самостоятельному MCP-серверу и дать агенту управление конкретной вкладкой по аренде. Не равен управлению учётными записями или правами GPTAdmin.

**Upstream:** [megamen32/bezbrowser](https://github.com/megamen32/bezbrowser), [описание и тесты](https://github.com/megamen32/bezbrowser/blob/d19ca342bc36ed7587308a82f7e0c5bdf3ed2e83/README.md). Сервер HTTP/stdio, состояние задач и receipts принадлежат BezBrowser; расширение использует API Chrome. Центральный Hub для связи сервера с расширением не обязателен. Node может предоставлять обычный зарегистрированный child MCP.

**Доверие:** bearer определяет авторизованного клиента, browser/profile identity и lease определяют конкретную область управления; общий client-id сам по себе не является отдельной аутентификацией. Неизвестный исход команды не следует повторять вслепую. Разрешения Chrome и действие в аккаунте — самостоятельная граница.

**Проверка:** upstream различает тесты с моделируемым Chrome API и отдельную реальную проверку Chromium; установка расширения не доказывает конкретный пользовательский сценарий. Версия и интеграция — [матрица](VERSIONS.md). При изменении lease, task receipt, identity или расширения обновить upstream README, эту страницу и тест сквозного пути через нужный child.
