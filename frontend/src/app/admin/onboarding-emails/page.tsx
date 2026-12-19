'use client';

import * as React from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { KeyRound, MailPlus, Pencil, Plus, Trash2 } from 'lucide-react';
import { toast } from 'sonner';
import { Badge, Btn, Card, Checkbox, Field, LoadingBlock, PageHeader, SelectBox, Tabs, TextArea, TextInput, useConfirm } from '@/components/desk/kit';
import { v2, parseApiError } from '@/lib/itsm/api';
import type { OnboardingEmail } from '@/lib/itsm/types';

type ListResp = { items: OnboardingEmail[]; placeholders: string[] };

const RECIPIENTS: Record<string, string> = {
  personal: 'Personal email',
  work: 'Work email (personal if no mailbox)',
  manager: 'Manager',
  handover: 'Person taking over',
};
const ANCHORS: Record<string, string> = {
  approved: 'Request approved',
  account_ready: 'Accounts ready',
  start_date: 'Start date',
  last_day: 'Last day',
};

/** "3 days before the start date, 09:00" */
function whenText(e: Pick<OnboardingEmail, 'anchor' | 'offset_days' | 'send_hour'>) {
  const anchor = ANCHORS[e.anchor]?.toLowerCase() ?? e.anchor;
  const n = Math.abs(e.offset_days);
  const days = `${n} day${n === 1 ? '' : 's'}`;
  const dated = e.anchor === 'start_date' || e.anchor === 'last_day';
  const hour = dated ? `, ${String(e.send_hour).padStart(2, '0')}:00` : '';
  if (e.offset_days === 0) return (dated ? `On the ${anchor === 'start date' ? 'start date' : 'last day'}` : `When the ${anchor === 'request approved' ? 'request is approved' : 'accounts are ready'}`) + hour;
  return `${days} ${e.offset_days < 0 ? 'before' : 'after'} the ${anchor}${hour}`;
}

const blank = (flow: 'joiner' | 'leaver'): Partial<OnboardingEmail> => ({
  flow,
  name: '',
  subject: '',
  title: '',
  body: '',
  button_label: '',
  button_url: '',
  recipient: flow === 'joiner' ? 'work' : 'personal',
  anchor: flow === 'joiner' ? 'start_date' : 'last_day',
  offset_days: 0,
  send_hour: 9,
  credentials: false,
  enabled: true,
});

export default function OnboardingEmailsPage() {
  const qc = useQueryClient();
  const confirm = useConfirm();
  const [flow, setFlow] = React.useState<'joiner' | 'leaver'>('joiner');
  const [editing, setEditing] = React.useState<Partial<OnboardingEmail> | null>(null);
  const { data, isLoading } = useQuery({ queryKey: ['onboarding-emails'], queryFn: () => v2.get<ListResp>('/onboarding-emails') });
  const del = useMutation({
    mutationFn: (id: string) => v2.del(`/onboarding-emails/${id}`),
    onSuccess: () => {
      toast.success('Email deleted');
      void qc.invalidateQueries({ queryKey: ['onboarding-emails'] });
    },
    onError: (e) => toast.error(parseApiError(e).message),
  });
  const toggle = useMutation({
    mutationFn: (e: OnboardingEmail) => v2.put(`/onboarding-emails/${e.id}`, { enabled: !e.enabled }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['onboarding-emails'] }),
    onError: (e) => toast.error(parseApiError(e).message),
  });
  if (isLoading || !data) return <LoadingBlock />;
  const items = data.items.filter((e) => e.flow === flow).sort((a, b) => a.position - b.position);
  return (
    <>
      <PageHeader
        title="Onboarding emails"
        subtitle="The emails a joiner or leaver request sends, and when. They go out from the service desk with your branding."
        icon={<MailPlus className="h-5 w-5" />}
        breadcrumbs={[{ label: 'Admin', href: '/admin' }, { label: 'Onboarding emails' }]}
        actions={<Btn variant="primary" className="whitespace-nowrap" icon={<Plus className="h-4 w-4" />} onClick={() => setEditing({ ...blank(flow), position: items.length + 1 })}>Add email</Btn>}
      />
      <Tabs className="mb-5" value={flow} onChange={(v) => setFlow(v as 'joiner' | 'leaver')} tabs={[{ value: 'joiner', label: 'Joiners' }, { value: 'leaver', label: 'Leavers' }]} />
      {editing ? (
        <Editor value={editing} placeholders={data.placeholders} onClose={() => setEditing(null)} />
      ) : (
        <div className="space-y-3">
          {items.map((e) => (
            <Card key={e.id} className={e.enabled ? '' : 'opacity-60'}>
              <div className="flex flex-wrap items-start justify-between gap-3">
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-semibold text-slate-900">{e.name}</span>
                    {e.credentials && (
                      <Badge className="bg-amber-50 text-amber-800 ring-amber-200">
                        <KeyRound className="mr-1 h-3 w-3" />
                        Sign-in details
                      </Badge>
                    )}
                    {!e.enabled && <Badge className="bg-slate-50 text-slate-600 ring-slate-200">Off</Badge>}
                  </div>
                  <div className="mt-0.5 text-sm text-slate-700">{e.subject}</div>
                  <div className="mt-1 text-xs text-slate-500">
                    {whenText(e)} · to {RECIPIENTS[e.recipient]?.toLowerCase() ?? e.recipient}
                  </div>
                </div>
                <div className="flex items-center gap-1">
                  <Btn size="sm" variant="ghost" onClick={() => toggle.mutate(e)}>{e.enabled ? 'Turn off' : 'Turn on'}</Btn>
                  <Btn size="sm" icon={<Pencil className="h-3.5 w-3.5" />} onClick={() => setEditing(e)}>Edit</Btn>
                  <Btn
                    size="sm"
                    variant="ghost"
                    aria-label={`Delete ${e.name}`}
                    icon={<Trash2 className="h-3.5 w-3.5" />}
                    onClick={async () => {
                      if (await confirm({ title: `Delete "${e.name}"?`, message: 'Requests already running keep the emails they scheduled.', confirmLabel: 'Delete', danger: true })) del.mutate(e.id);
                    }}
                  />
                </div>
              </div>
            </Card>
          ))}
          {items.length === 0 && <p className="text-sm text-slate-500">No {flow} emails yet.</p>}
        </div>
      )}
    </>
  );
}

function Editor({ value, placeholders, onClose }: { value: Partial<OnboardingEmail>; placeholders: string[]; onClose: () => void }) {
  const qc = useQueryClient();
  const [e, setE] = React.useState<Partial<OnboardingEmail>>(value);
  const [errors, setErrors] = React.useState<Record<string, string>>({});
  const [preview, setPreview] = React.useState<{ subject: string; html: string } | null>(null);
  const set = (patch: Partial<OnboardingEmail>) => setE((s) => ({ ...s, ...patch }));
  const save = useMutation({
    mutationFn: () => (e.id ? v2.put(`/onboarding-emails/${e.id}`, e) : v2.post('/onboarding-emails', e)),
    onSuccess: () => {
      toast.success('Email saved');
      void qc.invalidateQueries({ queryKey: ['onboarding-emails'] });
      onClose();
    },
    onError: (err) => {
      const p = parseApiError(err);
      setErrors(p.fields ?? {});
      toast.error(p.message);
    },
  });
  // Live preview with sample values.
  React.useEffect(() => {
    const t = window.setTimeout(() => {
      v2.post<{ subject: string; html: string }>('/onboarding-emails/preview', e).then(setPreview).catch(() => undefined);
    }, 500);
    return () => window.clearTimeout(t);
  }, [e]);
  const anchors = (e.flow === 'leaver' ? ['approved', 'last_day'] : ['approved', 'account_ready', 'start_date']).map((a) => ({ value: a, label: ANCHORS[a] }));
  const dated = e.anchor === 'start_date' || e.anchor === 'last_day';
  // [if taskflow] / [if mailbox] are conditions, not blanks to fill in.
  const brackets = /\[(?!if (?:taskflow|mailbox)\])[^\]]+\]/i.test(`${e.subject} ${e.title} ${e.body}`);
  return (
    <div className="grid gap-5 xl:grid-cols-2">
      <Card title={e.id ? `Edit: ${value.name}` : 'New email'}>
        <div className="space-y-3">
          <Field label="Name (shown on tickets)" error={errors.name}>
            <TextInput value={e.name ?? ''} onChange={(x) => set({ name: x.target.value })} />
          </Field>
          <Field label="Subject" error={errors.subject}>
            <TextInput value={e.subject ?? ''} onChange={(x) => set({ subject: x.target.value })} />
          </Field>
          <Field label="Heading in the email">
            <TextInput value={e.title ?? ''} onChange={(x) => set({ title: x.target.value })} />
          </Field>
          <Field label="Text" error={errors.body} hint="Blank line = new paragraph. **bold** for bold. Links become clickable. Start a paragraph with [if taskflow] or [if mailbox] to send it only to people who get that.">
            <TextArea rows={10} value={e.body ?? ''} onChange={(x) => set({ body: x.target.value })} />
          </Field>
          <div className="flex flex-wrap gap-1">
            {placeholders.map((p) => (
              <button
                key={p}
                type="button"
                onClick={() => navigator.clipboard.writeText(`{{${p}}}`).then(() => toast.success(`Copied {{${p}}}`))}
                className="rounded bg-slate-100 px-1.5 py-0.5 font-mono text-[11px] text-slate-600 hover:bg-blue-50 hover:text-blue-700"
              >
                {`{{${p}}}`}
              </button>
            ))}
          </div>
          {brackets && <p className="rounded-md bg-amber-50 p-2 text-xs text-amber-900">The text still has [square brackets] to fill in.</p>}
          <div className="grid gap-3 md:grid-cols-2">
            <Field label="Button text (optional)">
              <TextInput value={e.button_label ?? ''} onChange={(x) => set({ button_label: x.target.value })} />
            </Field>
            <Field label="Button link" error={errors.button_url}>
              <TextInput value={e.button_url ?? ''} onChange={(x) => set({ button_url: x.target.value })} placeholder="https://… or {{taskflow_url}}" />
            </Field>
          </div>
          <div className="grid gap-3 md:grid-cols-2">
            <Field label="Send to" error={errors.recipient}>
              <SelectBox value={e.recipient ?? 'work'} onChange={(v) => set({ recipient: v as OnboardingEmail['recipient'] })}
                options={Object.entries(RECIPIENTS).filter(([k]) => e.flow === 'leaver' || k !== 'handover').map(([value, label]) => ({ value, label }))} />
            </Field>
            <Field label="Counted from" error={errors.anchor}>
              <SelectBox value={e.anchor ?? 'start_date'} onChange={(v) => set({ anchor: v as OnboardingEmail['anchor'] })} options={anchors} />
            </Field>
            <Field label="Days (negative = before)" error={errors.offset_days}>
              <TextInput type="number" value={e.offset_days ?? 0} onChange={(x) => set({ offset_days: Number(x.target.value) || 0 })} />
            </Field>
            {dated && (
              <Field label="Hour to send (your time zone)" error={errors.send_hour}>
                <TextInput type="number" min={0} max={23} value={e.send_hour ?? 9} onChange={(x) => set({ send_hour: Math.max(0, Math.min(23, Number(x.target.value) || 0)) })} />
              </Field>
            )}
          </div>
          <p className="text-xs text-slate-500">{whenText({ anchor: e.anchor ?? 'start_date', offset_days: e.offset_days ?? 0, send_hour: e.send_hour ?? 9 })}. A time already past sends at once.</p>
          {e.flow === 'joiner' && (
            <Checkbox
              checked={!!e.credentials}
              onChange={(v) => set(v ? { credentials: true, anchor: 'account_ready', recipient: 'personal', offset_days: 0 } : { credentials: false })}
              label="This is the sign-in details email"
              description="It gets a box with the work email and the Zoho and TaskFlow one-time passwords. Only one email can be this one; its text is removed from TaskFlow after sending."
            />
          )}
          {errors.credentials && <p className="text-xs text-rose-600">{errors.credentials}</p>}
          <Checkbox checked={e.enabled ?? true} onChange={(v) => set({ enabled: v })} label="Send this email" />
          <div className="flex justify-end gap-2">
            <Btn variant="ghost" onClick={onClose}>Cancel</Btn>
            <Btn variant="primary" loading={save.isPending} onClick={() => save.mutate()}>Save email</Btn>
          </div>
        </div>
      </Card>
      <Card title="Preview (sample values)">
        {preview ? (
          <div className="space-y-2">
            <div className="text-sm">
              <span className="text-slate-500">Subject:</span> <b>{preview.subject}</b>
            </div>
            <iframe title="Email preview" sandbox="" srcDoc={preview.html} className="h-[640px] w-full rounded-md border border-slate-200 bg-white" />
          </div>
        ) : (
          <p className="text-sm text-slate-500">Type to see the email.</p>
        )}
      </Card>
    </div>
  );
}
