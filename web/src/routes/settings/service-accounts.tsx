import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Bot, Plus } from "lucide-react";
import { type FormEvent, useState } from "react";
import { ApiError, api, type Schemas, unwrap } from "@/api/client";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent } from "@/components/ui/dialog";
import { Field, Input, Select } from "@/components/ui/field";
import { Notice } from "@/components/ui/notice";
import { Empty, Sheet } from "@/components/ui/sheet";
import { SkeletonRows } from "@/components/ui/skeleton";
import { Table, Td, Th } from "@/components/ui/table";
import { t } from "@/copy";
import { CreateTokenDialog, TokenValue, tokenState } from "@/routes/agents";

type ServiceAccount = Schemas["ServiceAccount"];
type User = Schemas["UserRecord"];

const key = ["service-accounts"];

function messageOf(e: unknown): string {
  if (e instanceof ApiError) {
    if (e.code === "owner_inactive") return t("serviceAccounts.ownerInvalid");
    if (e.status === 403) return t("errors.forbidden");
    return e.message;
  }
  return t("errors.network");
}

/** The active people who can own a service account. */
function useOwners() {
  const users = useQuery({
    queryKey: ["users"],
    queryFn: async () => unwrap(await api.GET("/api/v1/users")).users,
  });
  return users.data?.filter((u) => u.kind === "person" && u.status === "active") ?? [];
}

function OwnerSelect({
  owners,
  value,
  onChange,
}: {
  owners: User[];
  value: string;
  onChange: (v: string) => void;
}) {
  return (
    <Field label={t("serviceAccounts.owner")} hint={t("serviceAccounts.ownerHint")}>
      {(p) => (
        <Select {...p} required value={value} onChange={(e) => onChange(e.target.value)}>
          <option value="">{t("serviceAccounts.chooseOwner")}</option>
          {owners.map((u) => (
            <option key={u.id} value={u.id}>
              {u.name} ({u.email})
            </option>
          ))}
        </Select>
      )}
    </Field>
  );
}

function CreateDialog({ onClose }: { onClose: () => void }) {
  const qc = useQueryClient();
  const owners = useOwners();
  const [name, setName] = useState("");
  const [owner, setOwner] = useState("");
  const create = useMutation({
    mutationFn: async () =>
      unwrap(await api.POST("/api/v1/service-accounts", { body: { name: name.trim(), ownerId: owner } })),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: key });
      qc.invalidateQueries({ queryKey: ["users"] });
      onClose();
    },
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    create.mutate();
  };
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={t("serviceAccounts.create")}
        description={t("serviceAccounts.createBody")}
        closeLabel={t("serviceAccounts.close")}
      >
        <form onSubmit={submit} className="flex flex-col gap-4">
          {create.isError && <Notice tone="danger">{messageOf(create.error)}</Notice>}
          <Field label={t("serviceAccounts.name")} hint={t("serviceAccounts.nameHint")}>
            {(p) => (
              <Input {...p} required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />
            )}
          </Field>
          <OwnerSelect owners={owners} value={owner} onChange={setOwner} />
          <div className="flex justify-end gap-2">
            <Button onClick={onClose}>{t("serviceAccounts.cancel")}</Button>
            <Button type="submit" variant="primary" disabled={!name.trim() || !owner || create.isPending}>
              {t("serviceAccounts.save")}
            </Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function OwnerDialog({ account, onClose }: { account: ServiceAccount; onClose: () => void }) {
  const qc = useQueryClient();
  const owners = useOwners();
  const [owner, setOwner] = useState(account.owner.status === "active" ? account.owner.id : "");
  const change = useMutation({
    mutationFn: async () =>
      unwrap(
        await api.PUT("/api/v1/service-accounts/{id}/owner", {
          params: { path: { id: account.id } },
          body: { ownerId: owner },
        }),
      ),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: key });
      onClose();
    },
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    change.mutate();
  };
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={t("serviceAccounts.changeOwner")}
        description={account.name}
        closeLabel={t("serviceAccounts.close")}
      >
        <form onSubmit={submit} className="flex flex-col gap-4">
          {change.isError && <Notice tone="danger">{messageOf(change.error)}</Notice>}
          <OwnerSelect owners={owners} value={owner} onChange={setOwner} />
          <div className="flex justify-end gap-2">
            <Button onClick={onClose}>{t("serviceAccounts.cancel")}</Button>
            <Button type="submit" variant="primary" disabled={!owner || change.isPending}>
              {t("serviceAccounts.saveOwner")}
            </Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/** Service accounts: users that cannot sign in and read through their groups. */
export function ServiceAccountsSheet() {
  const qc = useQueryClient();
  const list = useQuery({
    queryKey: key,
    queryFn: async () => unwrap(await api.GET("/api/v1/service-accounts")).serviceAccounts,
  });
  const [creating, setCreating] = useState(false);
  const [owning, setOwning] = useState<ServiceAccount>();
  const [confirm, setConfirm] = useState<ServiceAccount>();
  const [tokenFor, setTokenFor] = useState<ServiceAccount>();
  const [value, setValue] = useState<{ name: string; value: string }>();
  const [error, setError] = useState<string>();
  const refresh = () => qc.invalidateQueries({ queryKey: key });

  const deactivate = useMutation({
    mutationFn: async (id: string) =>
      unwrap(await api.POST("/api/v1/service-accounts/{id}/deactivate", { params: { path: { id } } })),
    onSuccess: () => {
      setConfirm(undefined);
      refresh();
      qc.invalidateQueries({ queryKey: ["users"] });
    },
    onError: (e) => {
      setConfirm(undefined);
      setError(messageOf(e));
    },
  });
  const revoke = useMutation({
    mutationFn: async (v: { id: string; tokenId: string }) =>
      unwrap(
        await api.DELETE("/api/v1/service-accounts/{id}/tokens/{tokenId}", {
          params: { path: { id: v.id, tokenId: v.tokenId } },
        }),
      ),
    onSuccess: refresh,
    onError: (e) => setError(messageOf(e)),
  });

  const createButton = (
    <Button variant="primary" onClick={() => setCreating(true)}>
      <Plus aria-hidden />
      {t("serviceAccounts.create")}
    </Button>
  );

  return (
    <Sheet title={t("serviceAccounts.title")} description={t("serviceAccounts.body")} actions={createButton}>
      {error && (
        <Notice tone="danger" className="mb-3">
          {error}
        </Notice>
      )}
      {value && (
        <div className="mb-3 flex flex-col gap-1">
          <p className="text-sm text-ink-muted">{t("serviceAccounts.tokenFor", { name: value.name })}</p>
          <TokenValue value={value.value} />
        </div>
      )}
      {list.isPending ? (
        <SkeletonRows label={t("app.loading")} rows={2} />
      ) : list.isError ? (
        <Notice tone="danger">{t("app.error")}</Notice>
      ) : list.data.length === 0 ? (
        <Empty action={createButton}>{t("serviceAccounts.empty")}</Empty>
      ) : (
        <Table>
          <thead>
            <tr>
              <Th>{t("serviceAccounts.colName")}</Th>
              <Th>{t("serviceAccounts.colOwner")}</Th>
              <Th>{t("serviceAccounts.colGroups")}</Th>
              <Th>{t("serviceAccounts.colTokens")}</Th>
              <Th className="text-right">{t("users.colActions")}</Th>
            </tr>
          </thead>
          <tbody>
            {list.data.map((a) => {
              const active = a.status === "active";
              return (
                <tr key={a.id} data-testid="service-account">
                  <Td>
                    <div className="flex items-center gap-2 font-medium">
                      <Bot className="size-4 text-ink-muted" aria-hidden />
                      {a.name}
                      {!active && <Badge tone="stale">{t("users.deactivated")}</Badge>}
                    </div>
                    <div className="font-mono text-xs text-ink-muted">{a.email}</div>
                  </Td>
                  <Td>
                    <div>{a.owner.name}</div>
                    {a.owner.status === "active" ? (
                      <div className="font-mono text-xs text-ink-muted">{a.owner.email}</div>
                    ) : (
                      <Badge tone="stale" className="whitespace-nowrap">
                        {t("serviceAccounts.ownerInactive")}
                      </Badge>
                    )}
                  </Td>
                  <Td>
                    {a.groups.length === 0 ? (
                      <span className="text-sm text-ink-muted">{t("serviceAccounts.noGroups")}</span>
                    ) : (
                      a.groups.map((g) => g.name).join(", ")
                    )}
                  </Td>
                  <Td>
                    {a.tokens.length === 0 ? (
                      <span className="text-sm text-ink-muted">{t("serviceAccounts.noTokens")}</span>
                    ) : (
                      <ul className="flex flex-col gap-1">
                        {a.tokens.map((k) => {
                          const s = tokenState(k);
                          return (
                            <li key={k.id} className="flex flex-wrap items-center gap-2 text-sm">
                              <span>{k.name}</span>
                              <span className="font-mono text-xs text-ink-muted">{k.start}…</span>
                              <Badge tone={s.tone}>{s.text}</Badge>
                              {!k.revokedAt && (
                                <Button
                                  size="sm"
                                  variant="ghost"
                                  aria-label={t("tokens.revokeName", { name: k.name })}
                                  disabled={revoke.isPending}
                                  onClick={() => {
                                    setError(undefined);
                                    revoke.mutate({ id: a.id, tokenId: k.id });
                                  }}
                                >
                                  {t("tokens.revoke")}
                                </Button>
                              )}
                            </li>
                          );
                        })}
                      </ul>
                    )}
                  </Td>
                  <Td className="text-right whitespace-nowrap">
                    {active && (
                      <>
                        <Button size="sm" variant="ghost" onClick={() => setTokenFor(a)}>
                          {t("serviceAccounts.createToken")}
                        </Button>
                        <Button size="sm" variant="ghost" onClick={() => setOwning(a)}>
                          {t("serviceAccounts.changeOwner")}
                        </Button>
                        <Button size="sm" variant="ghost" onClick={() => setConfirm(a)}>
                          {t("users.deactivate")}
                        </Button>
                      </>
                    )}
                  </Td>
                </tr>
              );
            })}
          </tbody>
        </Table>
      )}
      <p className="mt-3 text-sm text-ink-muted">{t("serviceAccounts.help")}</p>

      {creating && <CreateDialog onClose={() => setCreating(false)} />}
      {owning && <OwnerDialog account={owning} onClose={() => setOwning(undefined)} />}
      {tokenFor && (
        <CreateTokenDialog
          onClose={() => setTokenFor(undefined)}
          create={async (body) =>
            unwrap(
              await api.POST("/api/v1/service-accounts/{id}/tokens", {
                params: { path: { id: tokenFor.id } },
                body,
              }),
            )
          }
          onCreated={(v) => {
            setValue({ name: tokenFor.name, value: v });
            setTokenFor(undefined);
            refresh();
          }}
        />
      )}
      <Dialog open={!!confirm} onOpenChange={(o) => !o && setConfirm(undefined)}>
        <DialogContent title={t("users.deactivate")} closeLabel={t("serviceAccounts.close")}>
          <p>{t("serviceAccounts.confirmDeactivate", { name: confirm?.name ?? "" })}</p>
          <div className="flex justify-end gap-2">
            <Button onClick={() => setConfirm(undefined)}>{t("serviceAccounts.cancel")}</Button>
            <Button variant="danger" onClick={() => confirm && deactivate.mutate(confirm.id)}>
              {t("users.deactivate")}
            </Button>
          </div>
        </DialogContent>
      </Dialog>
    </Sheet>
  );
}
