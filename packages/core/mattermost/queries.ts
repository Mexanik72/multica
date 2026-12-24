import { queryOptions, useMutation, useQueryClient } from "@tanstack/react-query";
import type { MattermostChannelPermission } from "../types";
import { api } from "../api";

/** Query key namespace for everything Mattermost-installation-related.
 * Realtime sync invalidates `installations(wsId)` on `mattermost_installation:*`
 * events so the Settings panel updates without a manual refetch. */
export const mattermostKeys = {
  all: (wsId: string) => ["mattermost", wsId] as const,
  policy: (wsId: string, id: string) => [...mattermostKeys.all(wsId), "policy", id] as const,
  installations: (wsId: string) => [...mattermostKeys.all(wsId), "installations"] as const,
};

export const mattermostInstallationsOptions = (wsId: string) =>
  queryOptions({
    queryKey: mattermostKeys.installations(wsId),
    queryFn: () => api.listMattermostInstallations(wsId),
    enabled: !!wsId,
  });

export const mattermostPolicyOptions = (wsId: string, id: string) =>
  queryOptions({
    queryKey: mattermostKeys.policy(wsId, id),
    queryFn: () => api.getMattermostPolicy(wsId, id),
    enabled: !!wsId && !!id,
    retry: false,
  });

export function useSaveMattermostPolicy(wsId: string, id: string) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: (channels: MattermostChannelPermission[]) => api.setMattermostPolicy(wsId, id, channels),
    onSuccess: (policy) => client.setQueryData(mattermostKeys.policy(wsId, id), policy),
  });
}
