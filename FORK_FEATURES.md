# Доработки форка Multica

Здесь перечислены доработки ветки `Mexanik72/multica:fork/main` относительно `upstream/main`. Обновляйте этот список при добавлении, изменении или удалении доработки. Порядок синхронизации описан в [FORK_WORKFLOW.md](FORK_WORKFLOW.md).

## База upstream

База `fork/main` — [`c3bef7f6c`](https://github.com/multica-ai/multica/commit/c3bef7f6cad845a809efbdc22c5dd688d44eb4f8) из `upstream/main`. Со времени выхода `v0.13.0` в upstream добавили [942 коммита](https://github.com/multica-ai/multica/compare/35b54a3742bb51bdf5ffa688655367ec98044862...c3bef7f6cad845a809efbdc22c5dd688d44eb4f8). Обновление включает релиз `0.17.1` и более поздние изменения основной ветки.

- Для внешних клиентов в upstream появился [встроенный MCP-сервер](apps/docs/content/docs/multica-mcp.mdx) с OAuth 2.1, выбором рабочего пространства и прав на чтение или запись. Для подключения к `/w/<workspace-slug>/mcp` отдельный контейнер не нужен. Управление доступом Hermes к отдельным инструментам по-прежнему поддерживает форк.
- Workspace Docs включены по умолчанию. Для одновременного редактирования на self-hosted сервере нужны `COLLAB_SECRET` и профиль Compose `collab`. [Настройка](docker-compose.selfhost.yml)
- Self-hosted сервер поддерживает список разрешённых аккаунтов и опциональное шифрование параметров агентов и MCP через AWS KMS. Выдача задач Hermes и обнаружение инструментов используют тот же механизм расшифровки. [Настройка шифрования](docs/agent-secret-encryption.md)
- Upstream повторно доставляет задачи при потере ответа о назначении, а wakeups учитывают завершение блокирующих задач. [Блокировки](apps/docs/content/docs/assigning-issues.mdx), [повторная доставка](https://github.com/multica-ai/multica/pull/12061)

## Доработки в `fork/main`

| Доработка | Что добавлено | Документация и код |
| --- | --- | --- |
| Интеграция Mattermost | Бот принимает личные сообщения и упоминания в каналах, отвечает в тредах и создаёт задачи по команде `/issue`. Команды `/new`, `/clear` и `/help` управляют разговором и показывают справку. В self-hosted установках Mattermost доступен вместе с WeChat. | [Настройка и команды](apps/docs/content/docs/mattermost-bot-integration.mdx) |
| Вложения и подтверждение приёма в Mattermost | В задачу или разговор передаются вложения сообщения и корня треда. Принятое к обработке сообщение получает реакцию `eyes`. | [Входящие сообщения](server/internal/integrations/mattermost/inbound.go), [вложения](server/internal/integrations/mattermost/media.go) |
| Уведомления об упоминаниях в Mattermost | Общий бот отправляет личное сообщение при прямом упоминании пользователя в задаче или комментарии. Получатель определяется по имени пользователя Mattermost. | [Уведомления](server/internal/integrations/mattermost/mention_notifications.go) |
| Доступ Hermes к инструментам MCP | Для агента Hermes на назначенном runtime можно разрешать отдельные инструменты MCP рабочего пространства и переключать группы чтения и записи. Upstream позволяет включать и выключать сервер целиком. Ограничения на отдельные инструменты остаются доработкой форка. Контейнерный Hermes получает ограниченные назначения через ACP и существующий адрес Multica. | [Настройка доступа](packages/views/agents/components/tabs/mcp-tool-access-dialog.tsx), [MCP для контейнерного Hermes](CLI_AND_DAEMON.md#restricted-workspace-mcp-for-containerized-hermes) |
| Сохранение и просмотр навыков Hermes | Навыки, созданные во время задач, сохраняются на daemon отдельно для агента и профиля и переживают последующие запуски. Навыки агента и профиля доступны в списке при онлайн-runtime. Владелец runtime может просматривать содержимое. Отслеживание путей выбранных навыков и `/steer` из upstream работают вместе с этим хранилищем. | [Хранение навыков](server/internal/daemon/execenv/hermes_skills.go), [просмотр](server/internal/daemon/local_skills_hermes.go) |
| Docker-образы форка | CI проверяет self-hosted сборку и публикует образы backend, веб-клиента и дополнительного сервиса `collab` в GHCR с общим тегом коммита. | [Развёртывание](FORK_WORKFLOW.md#ci-для-docker), [workflow](.github/workflows/fork-docker.yml) |
| Руководство по достижению цели с wakeups | Пример настройки задачи, в которой агент продолжает работу по напоминаниям до достижения цели. | [Руководство](apps/docs/content/docs/reach-a-goal-with-wakeups.mdx) |
| Импорт навыков из Harness Hub | В self-hosted установках можно импортировать отдельный навык или пакет по ссылке. Обновление из источника сохраняет назначения агентов и метки, добавляет новые навыки и оставляет в рабочем пространстве навыки, удалённые из пакета. | [Настройка и импорт](apps/docs/content/docs/skills.mdx#importing-from-harness-hub), [установка и обновление](server/internal/handler/skill_hub_install.go) |
