"use client";

import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion, useIsPresent } from "motion/react";
import { useReducedMotion } from "@multica/core/appearance";
import {
  mattermostPolicyOptions,
  useSaveMattermostPolicy,
} from "@multica/core/mattermost/queries";
import type {
  MattermostChannelPermission,
  MattermostInstallation,
  MattermostPolicySettings,
} from "@multica/core/types";
import { Button } from "@multica/ui/components/ui/button";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "@multica/ui/components/ui/dialog";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@multica/ui/components/ui/select";
import { Spinner } from "@multica/ui/components/ui/spinner";
import { Switch } from "@multica/ui/components/ui/switch";
import { Hash, Trash2 } from "@multica/ui/icons";
import { UI_EASE_OUT, UI_MOTION_DURATION } from "@multica/ui/lib/motion";
import { useT, useTimeAgo } from "../../i18n";
import { IntegrationChannelIcon } from "./integration-channel-icon";

interface Props {
  installation: MattermostInstallation;
  canEdit: boolean;
}

export function MattermostPolicyDialog({ installation, canEdit }: Props) {
  const { t } = useT("settings");
  const [open, setOpen] = useState(false);
  const save = useSaveMattermostPolicy(
    installation.workspace_id,
    installation.id,
  );
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!save.isPending) setOpen(next);
      }}
      onOpenChangeComplete={(next) => {
        if (!next) save.reset();
      }}
    >
      <DialogTrigger
        render={<Button variant="outline" size="xs" />}
        aria-label={`${t(($) => $.mattermost.policy.title)} @${installation.bot_username}`}
      >
        {t(($) => $.mattermost.policy.title)}
      </DialogTrigger>
      <DialogContent
        animateSize
        className="sm:max-w-3xl"
        showCloseButton={!save.isPending}
      >
        <DialogHeader>
          <DialogTitle className="flex min-w-0 items-center gap-2 pr-7">
            <IntegrationChannelIcon channel="mattermost" />
            {t(($) => $.mattermost.policy.title)}
            <span className="min-w-0 truncate text-body font-normal text-muted-foreground">
              @{installation.bot_username}
            </span>
          </DialogTitle>
        </DialogHeader>
        <PolicyEditor
          installation={installation}
          canEdit={canEdit}
          saving={save.isPending}
          failed={save.isError}
          onSave={(settings) =>
            void save.mutateAsync(settings).then(
              () => setOpen(false),
              () => {},
            )
          }
        />
      </DialogContent>
    </Dialog>
  );
}

function PolicyEditor({
  installation,
  canEdit,
  saving,
  failed,
  onSave,
}: Props & {
  saving: boolean;
  failed: boolean;
  onSave: (settings: MattermostPolicySettings) => void;
}) {
  const { t } = useT("settings");
  const { t: common } = useT("common");
  const timeAgo = useTimeAgo();
  const query = useQuery(
    mattermostPolicyOptions(installation.workspace_id, installation.id),
  );
  const [draft, setDraft] = useState<MattermostChannelPermission[]>();
  const [directDraft, setDirectDraft] = useState<boolean>();
  if (query.isPending)
    return (
      <div
        className="animate-skeleton h-24 rounded-md"
        aria-label={common(($) => $.loading)}
      />
    );
  if (query.isError)
    return (
      <div role="alert" className="flex items-center justify-between gap-2">
        {t(($) => $.mattermost.policy.load_error)}
        <Button
          size="sm"
          variant="outline"
          onClick={() => void query.refetch()}
        >
          {t(($) => $.lark.install_retry)}
        </Button>
      </div>
    );
  const policy = query.data;
  const rows = draft ?? policy.channels;
  const directMessages = directDraft ?? policy.direct_messages;
  const names = new Map(policy.available.map(({ id, name }) => [id, name]));
  const choices = policy.available
    .filter((c) => !rows.some((row) => row.channel_id === c.id))
    .map((c) => ({ value: c.id, label: c.name }))
    .sort((a, b) => a.label.localeCompare(b.label));
  const refusal = policy.last_refusal;
  const reason = refusal?.reason;
  const refusalText =
    reason === "threads"
      ? t(($) => $.mattermost.policy.denied_threads)
      : reason === "posts"
        ? t(($) => $.mattermost.policy.denied_posts)
        : reason === "length"
          ? t(($) => $.mattermost.policy.denied_length)
          : reason === "channel"
            ? t(($) => $.mattermost.policy.denied_channel)
            : t(($) => $.mattermost.policy.denied_unknown);
  return (
    <>
      {policy.unreachable && (
        <p role="status" className="text-caption text-warning">
          {t(($) => $.mattermost.policy.offline)}
        </p>
      )}
      {!policy.configured && (
        <p className="text-body text-muted-foreground">
          {t(($) => $.mattermost.policy.legacy)}
        </p>
      )}
      {refusal && (
        <p className="break-words text-caption text-warning">
          {t(($) => $.mattermost.policy.refused, {
            channel: names.get(refusal.channel_id) ?? refusal.channel_id,
          })}{" "}
          · {timeAgo(refusal.at)} · {refusalText}
        </p>
      )}
      <div
        role="table"
        aria-label={t(($) => $.mattermost.policy.title)}
        className="min-w-0 overflow-x-auto rounded-lg border"
      >
        <div className="min-w-[36rem]">
          <div
            role="row"
            className={
              rowClass +
              " bg-surface-subtle py-2 text-center text-caption font-medium text-muted-foreground"
            }
          >
            <div role="columnheader" className="text-left">
              {t(($) => $.mattermost.policy.channel)}
            </div>
            <div role="columnheader">
              {t(($) => $.mattermost.policy.threads)}
            </div>
            <div role="columnheader">{t(($) => $.mattermost.policy.posts)}</div>
            <div role="columnheader">
              {t(($) => $.mattermost.policy.dialog)}
            </div>
          </div>
          <div role="rowgroup" className="max-h-[40vh] overflow-y-auto">
            <AnimatePresence initial={false}>
              {rows.map((row) => (
                <PolicyRow
                  key={row.channel_id}
                  row={row}
                  name={names.get(row.channel_id)}
                  canEdit={canEdit}
                  saving={saving}
                  offline={policy.unreachable}
                  onChange={(next) =>
                    setDraft(rows.map((item) => (item === row ? next : item)))
                  }
                  onRemove={() => setDraft(rows.filter((item) => item !== row))}
                />
              ))}
            </AnimatePresence>
            {!rows.length && policy.configured && (
              <div role="row">
                <div
                  role="cell"
                  className="px-3 py-5 text-center text-caption text-muted-foreground"
                >
                  {t(($) => $.mattermost.policy.empty)}
                </div>
              </div>
            )}
          </div>
        </div>
      </div>
      <p className="text-caption text-muted-foreground wrap-anywhere">
        {t(($) => $.mattermost.policy.discussion_help, {
          bot: installation.bot_username,
        })}
      </p>
      <div className="flex items-center justify-between gap-3">
        <div>
          <div className="text-body font-medium">
            {t(($) => $.mattermost.policy.direct_messages)}
          </div>
          <p className="text-caption text-muted-foreground">
            {t(($) => $.mattermost.policy.direct_help)}
          </p>
        </div>
        <Switch
          checked={directMessages}
          disabled={!canEdit || saving}
          aria-label={t(($) => $.mattermost.policy.direct_messages)}
          onCheckedChange={setDirectDraft}
        />
      </div>
      {failed && (
        <p role="alert" className="text-caption text-destructive">
          {t(($) => $.mattermost.policy.save_error)}
        </p>
      )}
      {canEdit && (
        <DialogFooter className="flex-wrap">
          <Select
            items={choices}
            value={null}
            disabled={saving || !choices.length}
            onValueChange={(id: string | null) => {
              if (id)
                setDraft([
                  ...rows,
                  {
                    channel_id: id,
                    allow_channel_posts: false,
                    allow_thread_replies: false,
                    dialog: "off",
                  },
                ]);
            }}
          >
            <SelectTrigger
              className="mr-auto"
              aria-label={t(($) => $.mattermost.policy.add)}
            >
              <SelectValue placeholder={t(($) => $.mattermost.policy.add)} />
            </SelectTrigger>
            <SelectContent>
              {choices.map(({ value, label }) => (
                <SelectItem key={value} value={value}>
                  <span className="max-w-72 truncate">{label}</span>
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <DialogClose render={<Button variant="outline" disabled={saving} />}>
            {common(($) => $.cancel)}
          </DialogClose>
          <Button
            disabled={
              saving || (!draft && directDraft === undefined && policy.configured)
            }
            aria-busy={saving}
            onClick={() =>
              onSave({ channels: rows, direct_messages: directMessages })
            }
          >
            {saving && <Spinner />}
            {common(($) => $.save)}
          </Button>
        </DialogFooter>
      )}
    </>
  );
}

const rowClass =
  "grid grid-cols-[minmax(0,1.45fr)_repeat(2,minmax(0,1fr))_minmax(9rem,1.35fr)_1.75rem] items-center gap-2 px-3 wrap-anywhere";

function PolicyRow({
  row,
  name,
  canEdit,
  offline,
  saving,
  onChange,
  onRemove,
}: {
  row: MattermostChannelPermission;
  name?: string;
  canEdit: boolean;
  offline: boolean;
  saving: boolean;
  onChange: (row: MattermostChannelPermission) => void;
  onRemove: () => void;
}) {
  const { t } = useT("settings");
  const present = useIsPresent();
  const reduced = useReducedMotion();
  const label = name ?? row.channel_id;
  const modes = [
    { value: "off", label: t(($) => $.mattermost.policy.off), disabled: false },
    {
      value: "linked",
      label: t(($) => $.mattermost.policy.linked),
      disabled: !name && row.dialog === "off",
    },
    {
      value: "everyone",
      label: t(($) => $.mattermost.policy.everyone),
      disabled: !name || !row.allow_thread_replies,
    },
  ] as const;
  return (
    <motion.div
      role="row"
      inert={!present}
      initial={{ height: 0, opacity: 0 }}
      animate={{ height: "auto", opacity: 1 }}
      exit={{ height: 0, opacity: 0 }}
      transition={{
        duration: reduced ? 0 : UI_MOTION_DURATION.fast,
        ease: UI_EASE_OUT,
      }}
      className="overflow-hidden"
    >
      <div role="presentation" className={rowClass + " min-h-12 border-t py-2"}>
        <div role="cell" className="min-w-0">
          <div className="flex items-center gap-1">
            <Hash className="size-4 shrink-0 text-muted-foreground" />
            <span className="truncate" title={label}>
              {label}
            </span>
          </div>
          {!name && !offline && (
            <div className="text-caption text-warning">
              {t(($) => $.mattermost.policy.missing)}
            </div>
          )}
        </div>
        {([
          ["allow_thread_replies", t(($) => $.mattermost.policy.threads)],
          ["allow_channel_posts", t(($) => $.mattermost.policy.posts)],
        ] as const).map(
          ([field, title]) => (
            <div role="cell" key={field} className="flex justify-center">
              <Switch
                checked={row[field]}
                disabled={!canEdit || saving || (!name && !row[field])}
                aria-label={`${title} · ${label}`}
                onCheckedChange={(checked) => {
                  const next = { ...row, [field]: checked };
                  if (
                    !next.allow_thread_replies &&
                    (!next.allow_channel_posts || next.dialog === "everyone")
                  ) {
                    next.dialog = "off";
                  }
                  onChange(next);
                }}
              />
            </div>
          ),
        )}
        <div role="cell">
          <Select
            items={modes}
            value={row.dialog}
            disabled={
              !canEdit ||
              saving ||
              (!row.allow_thread_replies && !row.allow_channel_posts)
            }
            onValueChange={(dialog) => {
              if (dialog) onChange({ ...row, dialog });
            }}
          >
            <SelectTrigger
              className="w-full"
              aria-label={`${t(($) => $.mattermost.policy.dialog)} · ${label}`}
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {modes.map(({ value, label: title, disabled }) => (
                <SelectItem key={value} value={value} disabled={disabled}>
                  {title}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        {canEdit && (
          <div role="cell">
            <Button
              variant="ghost"
              size="icon-sm"
              disabled={saving}
              aria-label={t(($) => $.mattermost.policy.remove, {
                channel: label,
              })}
              onClick={onRemove}
            >
              <Trash2 />
            </Button>
          </div>
        )}
      </div>
    </motion.div>
  );
}
