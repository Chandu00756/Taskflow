'use client';

import * as React from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Copy, Link2, Unlink } from 'lucide-react';
import { toast } from 'sonner';
import { Badge, Btn, Card, Checkbox, Field, LoadingBlock, TextInput, useConfirm } from '@/components/desk/kit';
import { v2, parseApiError } from '@/lib/itsm/api';
import { fmtDateTime } from '@/lib/itsm/format';

interface LinkStatus {
  available: boolean;
  linked: boolean;
  provider_name?: string;
  email?: string;
  last_used_at?: string | null;
}

/** Profile card: link or unlink the person's single sign-on account. */
export function SSOLinkCard() {
  const qc = useQueryClient();
  const confirm = useConfirm();
  const { data, isLoading } = useQuery({ queryKey: ['sso-link'], queryFn: () => v2.get<LinkStatus>('/sso/link') });
  const start = useMutation({
    mutationFn: () => v2.post<{ authorize_url: string }>('/sso/link/start', {}),
    onSuccess: (r) => window.location.assign(r.authorize_url),
    onError: (e) => toast.error(parseApiError(e).message),
  });
  const unlink = useMutation({
    mutationFn: () => v2.del('/sso/link'),
    onSuccess: () => {
      toast.success('Unlinked');
      void qc.invalidateQueries({ queryKey: ['sso-link'] });
    },
    onError: (e) => toast.error(parseApiError(e).message),
  });
  if (isLoading || !data) return <LoadingBlock />;
  if (!data.available) return null;
  const name = data.provider_name || 'single sign-on';
  return (
    <Card title={<span className="flex items-center gap-2"><Link2 className="h-4 w-4 text-slate-400" />Sign in with {name}</span>}>
      {data.linked ? (
        <div className="flex items-center justify-between gap-3">
          <div>
            <div className="flex items-center gap-2 font-medium text-slate-900">{data.email} <Badge className="bg-emerald-50 text-emerald-700">Linked</Badge></div>
            <div className="text-xs text-slate-500">
              {data.last_used_at ? `Last used ${fmtDateTime(data.last_used_at)}` : 'Not used to sign in yet'}
            </div>
          </div>
          <Btn
            size="sm"
            loading={unlink.isPending}
            onClick={async () => (await confirm({ title: `Unlink ${name}?`, message: `You will sign in with your password and passkey only, until you link it again.`, confirmLabel: 'Unlink', danger: true })) && unlink.mutate()}
          >
            <Unlink className="h-4 w-4" /> Unlink
          </Btn>
        </div>
      ) : (
        <div className="flex items-center justify-between gap-3">
          <p className="text-sm text-slate-600">Link your {name} work account once, then sign in to TaskFlow with it. Your passkey is still asked for where your role needs one.</p>
          <Btn size="sm" variant="primary" loading={start.isPending} onClick={() => start.mutate()}>
            <Link2 className="h-4 w-4" /> Link {name}
          </Btn>
        </div>
      )}
    </Card>
  );
}

interface SSOConfigData {
  enabled: boolean;
  provider_name: string;
  issuer: string;
  client_id: string;
  allowed_domain: string;
  has_secret: boolean;
  redirect_uri: string;
}

/** Admin card: the organization's OpenID Connect provider. */
export function SSOConfigCard() {
  const qc = useQueryClient();
  const { data, isLoading } = useQuery({ queryKey: ['sso-config'], queryFn: () => v2.get<SSOConfigData>('/sso/config') });
  const [form, setForm] = React.useState<SSOConfigData | null>(null);
  const [secret, setSecret] = React.useState('');
  const [errors, setErrors] = React.useState<Record<string, string>>({});
  React.useEffect(() => {
    if (data) setForm(data);
  }, [data]);
  const save = useMutation({
    mutationFn: () => v2.put<SSOConfigData>('/sso/config', { ...form, client_secret: secret || undefined }),
    onSuccess: (r) => {
      toast.success('Single sign-on saved');
      setSecret('');
      setErrors({});
      qc.setQueryData(['sso-config'], r);
    },
    onError: (e) => {
      const err = parseApiError(e);
      setErrors(err.fields ?? {});
      toast.error(err.message);
    },
  });
  if (isLoading || !form) return <LoadingBlock />;
  const set = (patch: Partial<SSOConfigData>) => setForm({ ...form, ...patch });
  return (
    <Card title="Single sign-on (OpenID Connect)">
      <div className="space-y-3">
        <Checkbox checked={form.enabled} onChange={(v) => set({ enabled: v })} label="Let people sign in with this provider" />
        <div className="grid gap-3 md:grid-cols-2">
          <Field label="Provider name" error={errors.provider_name}>
            <TextInput value={form.provider_name} onChange={(e) => set({ provider_name: e.target.value })} placeholder="Zoho" />
          </Field>
          <Field label="Work email domain" error={errors.allowed_domain}>
            <TextInput value={form.allowed_domain} onChange={(e) => set({ allowed_domain: e.target.value })} placeholder="kairvo.in" />
          </Field>
        </div>
        <Field label="Issuer" error={errors.issuer}>
          <TextInput value={form.issuer} onChange={(e) => set({ issuer: e.target.value })} placeholder="https://accounts.zoho.in" />
        </Field>
        <div className="grid gap-3 md:grid-cols-2">
          <Field label="Client ID" error={errors.client_id}>
            <TextInput value={form.client_id} onChange={(e) => set({ client_id: e.target.value })} />
          </Field>
          <Field label={form.has_secret ? 'Client secret (saved; type to replace)' : 'Client secret'} error={errors.client_secret}>
            <TextInput type="password" autoComplete="off" value={secret} onChange={(e) => setSecret(e.target.value)} placeholder={form.has_secret ? '••••••••' : ''} />
          </Field>
        </div>
        <div className="rounded-md bg-slate-50 p-3">
          <div className="mb-1 text-xs font-medium uppercase tracking-wide text-slate-500">Redirect URI for the provider</div>
          <div className="flex items-center gap-2">
            <code className="flex-1 break-all rounded bg-white px-2 py-1 font-mono text-xs">{form.redirect_uri}</code>
            <Btn size="xs" aria-label="Copy redirect URI" onClick={() => navigator.clipboard.writeText(form.redirect_uri).then(() => toast.success('Copied'))}>
              <Copy className="h-3.5 w-3.5" />
            </Btn>
          </div>
          <p className="mt-2 text-xs text-slate-500">
            People link their account from their profile once. Nobody is created on first sign-in, and accounts that need a passkey still use it.
          </p>
        </div>
        <div className="flex justify-end">
          <Btn variant="primary" loading={save.isPending} onClick={() => save.mutate()}>Save single sign-on</Btn>
        </div>
      </div>
    </Card>
  );
}
