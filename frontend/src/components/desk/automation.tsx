'use client';

import * as React from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { KeyRound, Pencil, Play, Send, Square, X } from 'lucide-react';
import { toast } from 'sonner';
import { Badge, Btn, Card, Field, Modal, StatusBadge, TextArea, TextInput, useConfirm } from '@/components/desk/kit';
import { v2, parseApiError } from '@/lib/itsm/api';
import { fmtDateTime } from '@/lib/itsm/format';
import type { AutomationEmail, PeopleJob } from '@/lib/itsm/types';

type Resp = { job: PeopleJob | null; log?: { at: string; text: string }[]; emails?: AutomationEmail[] };

const STATE_TEXT: Record<PeopleJob['state'], string> = {
  queued: 'Working',
  running: 'Working',
  waiting_password: 'Needs the Zoho password',
  waiting_date: 'Waiting for the last day',
  done: 'Done',
  failed: 'Stopped',
  cancelled: 'Cancelled',
};

const STATE_CLASS: Record<PeopleJob['state'], string> = {
  queued: 'bg-blue-50 text-blue-700 ring-blue-200',
  running: 'bg-blue-50 text-blue-700 ring-blue-200',
  waiting_password: 'bg-amber-50 text-amber-800 ring-amber-200',
  waiting_date: 'bg-slate-50 text-slate-700 ring-slate-200',
  done: 'bg-emerald-50 text-emerald-700 ring-emerald-200',
  failed: 'bg-rose-50 text-rose-700 ring-rose-200',
  cancelled: 'bg-slate-50 text-slate-500 ring-slate-200',
};

/** Ticket card for a joiner or leaver request that TaskFlow runs against Zoho. */
export function AutomationCard({ ticketId, canManage }: { ticketId: string; canManage: boolean }) {
  const qc = useQueryClient();
  const confirm = useConfirm();
  const key = ['ticket', ticketId, 'automation'];
  const { data } = useQuery({
    queryKey: key,
    queryFn: () => v2.get<Resp>(`/tickets/${ticketId}/automation`),
    refetchInterval: (q) => {
      const s = (q.state.data as Resp | undefined)?.job?.state;
      return s === 'queued' || s === 'running' ? 4000 : 60_000;
    },
  });
  const [password, setPassword] = React.useState('');
  const [editing, setEditing] = React.useState<AutomationEmail | null>(null);
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: key });
    void qc.invalidateQueries({ queryKey: ['ticket', ticketId] });
  };
  const act = useMutation({
    mutationFn: ({ path, body }: { path: string; body?: unknown }) => v2.post(`/tickets/${ticketId}${path}`, body ?? {}),
    onSuccess: (_, v) => {
      if (v.path.endsWith('/password')) setPassword('');
      refresh();
    },
    onError: (e) => toast.error(parseApiError(e).message),
  });
  const job = data?.job;
  if (!job) return null;
  const title = job.kind === 'joiner' ? 'Joiner automation' : 'Leaver automation';
  const emails = data?.emails ?? [];
  const busy = job.state === 'queued' || job.state === 'running';
  return (
    <Card title={title} actions={<Badge className={STATE_CLASS[job.state]}>{STATE_TEXT[job.state]}</Badge>}>
      <div className="space-y-4 text-sm">
        <div className="grid gap-1 text-slate-700 sm:grid-cols-2">
          <div>
            <span className="text-slate-500">Work email:</span> {job.work_email || '—'}
          </div>
          <div>
            <span className="text-slate-500">Personal email:</span> {job.personal_email || '—'}
          </div>
          {job.kind === 'joiner' && (
            <div>
              <span className="text-slate-500">Zoho Mail mailbox:</span> {job.mailbox ? 'yes' : 'no'}
            </div>
          )}
          {job.account_ready_at && (
            <div>
              <span className="text-slate-500">Accounts ready:</span> {fmtDateTime(job.account_ready_at)}
            </div>
          )}
        </div>

        {job.state === 'waiting_password' && canManage && (
          <form
            className="space-y-2 rounded-md border border-amber-200 bg-amber-50 p-3"
            onSubmit={(e) => {
              e.preventDefault();
              act.mutate({ path: '/automation/password', body: { password } });
            }}
          >
            <p className="text-amber-900">
              In the Zoho admin console open <b>Users</b>, then <b>{job.work_email}</b>, choose <b>Reset password</b>, and paste the one-time password Zoho shows.
              TaskFlow then creates the TaskFlow account and emails both sign-in details to {job.personal_email}.
            </p>
            <div className="flex gap-2">
              <TextInput type="password" autoComplete="off" value={password} onChange={(e) => setPassword(e.target.value)} placeholder="Zoho one-time password" className="flex-1" />
              <Btn type="submit" variant="primary" icon={<KeyRound className="h-4 w-4" />} loading={act.isPending} disabled={password.trim().length < 6}>
                Continue
              </Btn>
            </div>
            <p className="text-xs text-amber-800">It is kept encrypted only until the email is queued, and never shown again.</p>
          </form>
        )}

        {job.state === 'failed' && (
          <div className="space-y-2 rounded-md border border-rose-200 bg-rose-50 p-3 text-rose-900">
            <p>{job.last_error}</p>
            {canManage && (
              <Btn size="sm" icon={<Play className="h-3.5 w-3.5" />} loading={act.isPending} onClick={() => act.mutate({ path: '/automation/run' })}>
                Retry
              </Btn>
            )}
          </div>
        )}

        {job.state === 'waiting_date' && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-md bg-slate-50 p-3 text-slate-700">
            <span>Accounts are switched off {job.run_after ? `at ${fmtDateTime(job.run_after)}` : 'at the end of the last day'}.</span>
            {canManage && (
              <Btn
                size="sm"
                icon={<Play className="h-3.5 w-3.5" />}
                onClick={async () => {
                  if (await confirm({ title: 'Switch the accounts off now?', message: `${job.work_email} loses access to Zoho and TaskFlow straight away.`, confirmLabel: 'Switch off now', danger: true }))
                    act.mutate({ path: '/automation/run' });
                }}
              >
                Run now
              </Btn>
            )}
          </div>
        )}

        {busy && <p className="text-slate-500">TaskFlow is working on this request…</p>}

        {emails.length > 0 && (
          <div>
            <div className="mb-2 text-xs font-medium uppercase tracking-wide text-slate-500">Emails</div>
            <div className="divide-y divide-slate-100 rounded-md border border-slate-200">
              {emails.map((e) => (
                <div key={e.id} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2">
                  <div className="min-w-0">
                    <div className="flex items-center gap-2">
                      <span className="font-medium text-slate-900">{e.label}</span>
                      {e.sensitive && <KeyRound className="h-3.5 w-3.5 text-amber-600" aria-label="Sign-in details" />}
                      <StatusBadge status={e.status} />
                    </div>
                    <div className="truncate text-xs text-slate-500">
                      to {e.to} · {e.sent_at ? `sent ${fmtDateTime(e.sent_at)}` : e.send_after ? `${e.status === 'queued' ? 'goes' : 'was due'} ${fmtDateTime(e.send_after)}` : ''}
                      {e.last_error && e.status !== 'sent' ? ` · ${e.last_error}` : ''}
                    </div>
                  </div>
                  {canManage && e.status === 'queued' && (
                    <div className="flex gap-1">
                      <Btn size="xs" icon={<Send className="h-3 w-3" />} onClick={() => act.mutate({ path: `/emails/${e.id}/send-now` })}>Send now</Btn>
                      {!e.sensitive && <Btn size="xs" icon={<Pencil className="h-3 w-3" />} onClick={() => setEditing(e)}>Edit</Btn>}
                      <Btn size="xs" variant="ghost" aria-label={`Cancel ${e.label}`} icon={<X className="h-3 w-3" />} onClick={() => act.mutate({ path: `/emails/${e.id}/cancel` })} />
                    </div>
                  )}
                </div>
              ))}
            </div>
          </div>
        )}

        {data?.log && data.log.length > 0 && (
          <details className="text-xs text-slate-500">
            <summary className="cursor-pointer">History</summary>
            <ul className="mt-1 space-y-0.5">
              {data.log.map((l, i) => (
                <li key={i}>
                  {fmtDateTime(l.at)}: {l.text}
                </li>
              ))}
            </ul>
          </details>
        )}

        {canManage && !['done', 'cancelled', 'running'].includes(job.state) && (
          <div className="flex justify-end">
            <Btn
              size="sm"
              variant="ghost"
              icon={<Square className="h-3.5 w-3.5" />}
              onClick={async () => {
                if (await confirm({ title: 'Stop this automation?', message: 'Nothing more is done in Zoho or TaskFlow, and unsent emails are cancelled.', confirmLabel: 'Stop', danger: true }))
                  act.mutate({ path: '/automation/cancel' });
              }}
            >
              Stop automation
            </Btn>
          </div>
        )}
      </div>
      {editing && <EditEmail ticketId={ticketId} email={editing} onClose={() => setEditing(null)} onSaved={refresh} />}
    </Card>
  );
}

function EditEmail({ ticketId, email, onClose, onSaved }: { ticketId: string; email: AutomationEmail; onClose: () => void; onSaved: () => void }) {
  const [subject, setSubject] = React.useState(email.subject);
  const [body, setBody] = React.useState(email.body);
  const save = useMutation({
    mutationFn: () => v2.put(`/tickets/${ticketId}/emails/${email.id}`, { subject, body }),
    onSuccess: () => {
      toast.success('Email updated');
      onSaved();
      onClose();
    },
    onError: (e) => toast.error(parseApiError(e).message),
  });
  return (
    <Modal open onClose={onClose} title={`Edit: ${email.label}`}>
      <div className="space-y-3">
        <Field label="Subject">
          <TextInput value={subject} onChange={(e) => setSubject(e.target.value)} />
        </Field>
        <Field label="Text" hint="Blank line = new paragraph. This changes only this person's email.">
          <TextArea rows={12} value={body} onChange={(e) => setBody(e.target.value)} />
        </Field>
        <div className="flex justify-end gap-2">
          <Btn variant="ghost" onClick={onClose}>Cancel</Btn>
          <Btn variant="primary" loading={save.isPending} onClick={() => save.mutate()}>Save</Btn>
        </div>
      </div>
    </Modal>
  );
}
