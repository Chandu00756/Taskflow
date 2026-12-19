'use client';

import * as React from 'react';
import { useRouter, useSearchParams } from 'next/navigation';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertTriangle, CheckCircle2, Copy, Plug, RefreshCw, Unplug } from 'lucide-react';
import { toast } from 'sonner';
import { Badge, Btn, Card, Field, LoadingBlock, PageHeader, SelectBox, TextInput, useConfirm } from '@/components/desk/kit';
import { v2, parseApiError } from '@/lib/itsm/api';
import { fmtDateTime } from '@/lib/itsm/format';
import type { ZohoStatus } from '@/lib/itsm/types';

const DATA_CENTERS = [
  { value: 'in', label: 'India (zoho.in)' },
  { value: 'com', label: 'United States (zoho.com)' },
  { value: 'eu', label: 'Europe (zoho.eu)' },
  { value: 'com.au', label: 'Australia (zoho.com.au)' },
  { value: 'jp', label: 'Japan (zoho.jp)' },
  { value: 'ca', label: 'Canada (zohocloud.ca)' },
  { value: 'sa', label: 'Saudi Arabia (zoho.sa)' },
];

const KIND_LABELS: Record<string, string> = { user: 'people', group: 'groups', department: 'departments', designation: 'job titles', location: 'locations' };

export default function IntegrationsPage() {
  return (
    <React.Suspense fallback={<LoadingBlock />}>
      <Integrations />
    </React.Suspense>
  );
}

function Integrations() {
  return (
    <>
      <PageHeader
        title="Integrations"
        subtitle="Connect the systems TaskFlow works with."
        icon={<Plug className="h-5 w-5" />}
        breadcrumbs={[{ label: 'Admin', href: '/admin' }, { label: 'Integrations' }]}
      />
      <ZohoCard />
    </>
  );
}

function ZohoCard() {
  const qc = useQueryClient();
  const confirm = useConfirm();
  const router = useRouter();
  const sp = useSearchParams();
  const { data, isLoading } = useQuery({ queryKey: ['zoho'], queryFn: () => v2.get<ZohoStatus>('/integrations/zoho') });
  const [form, setForm] = React.useState({ data_center: 'in', client_id: '', mail_domain: '' });
  const [secret, setSecret] = React.useState('');
  const [errors, setErrors] = React.useState<Record<string, string>>({});
  React.useEffect(() => {
    if (data) setForm({ data_center: data.data_center || 'in', client_id: data.client_id, mail_domain: data.mail_domain });
  }, [data]);
  const fail = (e: unknown) => {
    const err = parseApiError(e);
    setErrors(err.fields ?? {});
    toast.error(err.message);
  };
  const done = (r: ZohoStatus, msg: string) => {
    qc.setQueryData(['zoho'], r);
    setErrors({});
    toast.success(msg);
  };
  const save = useMutation({
    mutationFn: () => v2.put<ZohoStatus>('/integrations/zoho', { ...form, client_secret: secret || undefined }),
    onSuccess: (r) => {
      setSecret('');
      done(r, 'Zoho settings saved');
    },
    onError: fail,
  });
  const connect = useMutation({
    mutationFn: () => v2.post<{ authorize_url: string }>('/integrations/zoho/connect'),
    onSuccess: (r) => window.location.assign(r.authorize_url),
    onError: fail,
  });
  const sync = useMutation({ mutationFn: () => v2.post<ZohoStatus>('/integrations/zoho/sync'), onSuccess: (r) => done(r, 'Synced with Zoho'), onError: fail });
  const disconnect = useMutation({ mutationFn: () => v2.del<ZohoStatus>('/integrations/zoho'), onSuccess: (r) => done(r, 'Zoho disconnected'), onError: fail });

  // Zoho sends the admin back here with ?code=&state= (or ?error=).
  const handled = React.useRef(false);
  React.useEffect(() => {
    const state = sp.get('state');
    if (!state || handled.current) return;
    handled.current = true;
    const body = { state, code: sp.get('code') ?? '', error: sp.get('error') ?? '' };
    router.replace('/admin/integrations');
    v2.post<ZohoStatus>('/integrations/zoho/callback', body)
      .then((r) => done(r, `Zoho connected${r.zoho_org_name ? `: ${r.zoho_org_name}` : ''}`))
      .catch(fail);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  if (isLoading || !data) return <LoadingBlock />;
  const consoleURL = `https://api-console.zoho.${form.data_center || 'in'}`;
  const counts = Object.entries(data.counts);
  return (
    <Card
      title="Zoho Directory and Zoho Mail"
      actions={data.connected ? <Badge className="bg-emerald-50 text-emerald-700 ring-emerald-200">Connected</Badge> : <Badge className="bg-slate-50 text-slate-600 ring-slate-200">Not connected</Badge>}
    >
      <div className="space-y-5 text-sm">
        <p className="text-slate-600">
          With Zoho connected, the <b>New joiner</b> and <b>Leaver</b> requests run themselves once approved: TaskFlow creates or switches off the Zoho account,
          mailbox and groups, the TaskFlow account, and sends the sign-in details and onboarding emails. Request forms pick departments, job titles, managers,
          locations and groups straight from Zoho.
        </p>

        {data.connected && (
          <div className="space-y-3 rounded-lg border border-slate-200 p-4">
            <div className="flex flex-wrap items-center gap-x-6 gap-y-1">
              <span>
                <span className="text-slate-500">Organization:</span> <b>{data.zoho_org_name || data.zoho_org_id || '—'}</b>
              </span>
              <span className="inline-flex items-center gap-1">
                {data.mail_ready ? <CheckCircle2 className="h-4 w-4 text-emerald-600" /> : <AlertTriangle className="h-4 w-4 text-amber-600" />}
                {data.mail_ready ? 'Zoho Mail ready (mailboxes can be created)' : 'Zoho Mail not reachable: mailboxes cannot be created'}
              </span>
              <span className="text-slate-500">Connected {fmtDateTime(data.connected_at)}</span>
            </div>
            <div className="text-slate-600">
              Last sync {data.last_sync_at ? fmtDateTime(data.last_sync_at) : 'never'}
              {counts.length > 0 && <> · {counts.map(([k, n]) => `${n} ${KIND_LABELS[k] ?? k}`).join(', ')}</>}
            </div>
            {!data.mail_ready && data.mail_error && (
              <div className="rounded-md bg-amber-50 p-2 text-amber-900">
                Zoho Mail: {data.mail_error}. Click <b>Sync now</b> to try again, or <b>Connect again</b> if a Zoho Mail permission is missing.
              </div>
            )}
            {data.last_sync_error && <div className="rounded-md bg-rose-50 p-2 text-rose-800">{data.last_sync_error}</div>}
            {data.missing_scopes.length > 0 && (
              <div className="rounded-md bg-amber-50 p-2 text-amber-900">
                Zoho did not grant: {data.missing_scopes.join(', ')}. Steps that need them become tasks on the ticket. Connect again to approve them.
              </div>
            )}
            <div className="flex flex-wrap gap-2">
              <Btn icon={<RefreshCw className="h-4 w-4" />} loading={sync.isPending} onClick={() => sync.mutate()}>Sync now</Btn>
              <Btn icon={<Plug className="h-4 w-4" />} loading={connect.isPending} onClick={() => connect.mutate()}>Connect again</Btn>
              <Btn
                variant="ghost"
                icon={<Unplug className="h-4 w-4" />}
                loading={disconnect.isPending}
                onClick={async () => {
                  if (await confirm({ title: 'Disconnect Zoho?', message: 'Joiner and leaver requests stop running until Zoho is connected again.', confirmLabel: 'Disconnect', danger: true })) disconnect.mutate();
                }}
              >
                Disconnect
              </Btn>
            </div>
          </div>
        )}

        <div className="space-y-3">
          <div className="font-medium text-slate-900">{data.connected ? 'Settings' : 'Set up (once)'}</div>
          {!data.connected && (
            <ol className="list-decimal space-y-1 pl-5 text-slate-600">
              <li>
                Open the{' '}
                <a href={consoleURL} target="_blank" rel="noreferrer" className="text-blue-600 hover:underline">
                  Zoho API console
                </a>{' '}
                signed in as a Zoho admin, choose <b>Add Client</b>, then <b>Server-based Applications</b>.
              </li>
              <li>Name it TaskFlow, use this site as the homepage, and paste the redirect URI below. Create it and copy the client ID and secret.</li>
              <li>Paste them here with your email domain, save, then click <b>Connect Zoho</b> and approve.</li>
            </ol>
          )}
          <div className="rounded-md bg-slate-50 p-3">
            <div className="mb-1 text-xs font-medium uppercase tracking-wide text-slate-500">Redirect URI</div>
            <div className="flex items-center gap-2">
              <code className="flex-1 break-all rounded bg-white px-2 py-1 font-mono text-xs">{data.redirect_uri}</code>
              <Btn size="xs" aria-label="Copy redirect URI" onClick={() => navigator.clipboard.writeText(data.redirect_uri).then(() => toast.success('Copied'))}>
                <Copy className="h-3.5 w-3.5" />
              </Btn>
            </div>
          </div>
          <div className="grid gap-3 md:grid-cols-3">
            <Field label="Zoho data centre" error={errors.data_center}>
              <SelectBox value={form.data_center} onChange={(v) => setForm({ ...form, data_center: v })} options={DATA_CENTERS} />
            </Field>
            <Field label="Email domain for new accounts" error={errors.mail_domain} hint="firstname.lastname@ this domain">
              <TextInput value={form.mail_domain} onChange={(e) => setForm({ ...form, mail_domain: e.target.value })} placeholder="kairvo.in" />
            </Field>
            <div />
            <Field label="Client ID" error={errors.client_id}>
              <TextInput value={form.client_id} onChange={(e) => setForm({ ...form, client_id: e.target.value })} />
            </Field>
            <Field label={data.has_secret ? 'Client secret (saved; type to replace)' : 'Client secret'} error={errors.client_secret}>
              <TextInput type="password" autoComplete="off" value={secret} onChange={(e) => setSecret(e.target.value)} placeholder={data.has_secret ? '••••••••' : ''} />
            </Field>
          </div>
          <div className="flex flex-wrap justify-end gap-2">
            <Btn loading={save.isPending} onClick={() => save.mutate()}>Save settings</Btn>
            {!data.connected && (
              <Btn variant="primary" icon={<Plug className="h-4 w-4" />} disabled={!data.has_secret || !data.client_id} loading={connect.isPending} onClick={() => connect.mutate()}>
                Connect Zoho
              </Btn>
            )}
          </div>
          <details className="text-xs text-slate-500">
            <summary className="cursor-pointer">Permissions TaskFlow asks Zoho for</summary>
            <p className="mt-1 break-words">{data.wanted_scopes.join(', ')}</p>
            <p className="mt-1">Delete permissions are used only to switch off leavers and take them out of groups.</p>
          </details>
        </div>
      </div>
    </Card>
  );
}
