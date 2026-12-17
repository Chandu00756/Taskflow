'use client';

import * as React from 'react';
import Link from 'next/link';
import { useParams } from 'next/navigation';
import { useMutation } from '@tanstack/react-query';
import { AlertTriangle, ShieldCheck } from 'lucide-react';
import { toast } from 'sonner';
import { RecordDetail } from '@/components/desk/itil';
import { changePayload, changeToForm, useChangeFields } from '@/components/desk/itil-config';
import { Avatar, Btn, Card, Field, Modal, MultiSelect, PriorityBadge, SelectBox, StatusBadge, Badge, TextArea } from '@/components/desk/kit';
import { useAgentOptions, useGroupOptions } from '@/components/desk/pickers';
import { v2, parseApiError } from '@/lib/itsm/api';
import { useCan, useChangeTypes, useMe } from '@/lib/itsm/hooks';
import { fmtDateTime, labelize, timeAgo } from '@/lib/itsm/format';
import type { Approval, Change } from '@/lib/itsm/types';

type ChangeData = { change: Change; approvals: Approval[]; conflicts: { id: string; display_id: string; subject: string; planned_start: string; shared_assets: number }[] };

export default function ChangePage() {
  const { id } = useParams<{ id: string }>();
  const { properties, sections } = useChangeFields();
  const changeTypes = useChangeTypes();
  const can = useCan();
  const [approvalOpen, setApprovalOpen] = React.useState(false);
  return (
    <RecordDetail<Change>
      id={id}
      cfg={{
        module: 'changes',
        singular: 'Change',
        managePriv: 'changes.manage',
        fetchPath: (x) => `/changes/${x}`,
        extract: (d) => (d as ChangeData).change,
        title: (c) => c.subject,
        displayId: (c) => c.display_id,
        badges: (c) => (
          <>
            <StatusBadge status={c.status} />
            <Badge className="bg-slate-100 text-slate-700 ring-slate-500/20">{changeTypes.label(c.change_type)}</Badge>
            <PriorityBadge priority={c.priority} />
            <StatusBadge status={c.approval_status} label={`Approval: ${labelize(c.approval_status)}`} />
            {c.release && <Link href={`/releases/${c.release.id}`} className="text-xs text-blue-600 hover:underline">{c.release.name}</Link>}
          </>
        ),
        headerActions: (c, _d, refresh) =>
          can('changes.manage') && c.status !== 'closed' ? (
            <>
              <Btn size="sm" variant="primary" icon={<ShieldCheck className="h-4 w-4" />} onClick={() => setApprovalOpen(true)}>
                Request approval
              </Btn>
              <ApprovalRequest open={approvalOpen} onClose={() => setApprovalOpen(false)} changeId={c.id} onDone={refresh} />
            </>
          ) : null,
        topContent: (_c, d, refresh) => {
          const data = d as ChangeData;
          return (
            <div className="mb-5 space-y-3">
              {data.conflicts.length > 0 && (
                <div className="rounded-lg border border-amber-300 bg-amber-50 p-4">
                  <div className="flex items-center gap-2 text-sm font-semibold text-amber-900">
                    <AlertTriangle className="h-4 w-4" /> Schedule conflicts
                  </div>
                  <ul className="mt-2 space-y-1 text-sm text-amber-900">
                    {data.conflicts.map((x) => (
                      <li key={x.id}>
                        <Link href={`/changes/${x.id}`} className="font-medium underline">{x.display_id}</Link> {x.subject} — {fmtDateTime(x.planned_start)}
                        {x.shared_assets > 0 && <span className="ml-1 font-semibold">({x.shared_assets} shared asset{x.shared_assets > 1 ? 's' : ''})</span>}
                      </li>
                    ))}
                  </ul>
                </div>
              )}
              {data.approvals.length > 0 && (
                <Card title="Approvals">
                  <ul className="divide-y divide-slate-100">
                    {data.approvals.map((a) => (
                      <li key={a.id} className="flex items-center gap-3 py-2">
                        <Avatar name={a.approver?.name} src={a.approver?.avatar_url} size="sm" />
                        <div className="min-w-0 flex-1 text-sm">
                          <div className="text-slate-900">{a.approver?.name}</div>
                          <div className="text-xs text-slate-500">
                            Requested {timeAgo(a.created_at)}
                            {a.remark && ` · “${a.remark}”`}
                          </div>
                        </div>
                        <StatusBadge status={a.status} />
                        {a.status === 'requested' && <RemoveApprover approval={a} onDone={refresh} />}
                      </li>
                    ))}
                  </ul>
                </Card>
              )}
            </div>
          );
        },
        propertyFields: properties,
        sections,
        toForm: (c) => changeToForm(c as unknown as Record<string, unknown>),
        toPayload: changePayload,
        associationTypes: ['ticket', 'problem', 'release', 'asset'],
        isDeleted: (c) => c.is_deleted,
      }}
    />
  );
}

/** Account admins can take an approver off a pending approval (for example someone who has left). */
function RemoveApprover({ approval, onDone }: { approval: Approval; onDone: () => void }) {
  const { data: me } = useMe();
  const [open, setOpen] = React.useState(false);
  const [reason, setReason] = React.useState('');
  const remove = useMutation({
    mutationFn: () => v2.del(`/approvals/${approval.id}?reason=${encodeURIComponent(reason)}`),
    onSuccess: () => {
      toast.success(`${approval.approver?.name ?? 'Approver'} removed`);
      setOpen(false);
      setReason('');
      onDone();
    },
    onError: (e) => toast.error(parseApiError(e).message),
  });
  if (!me?.is_account_admin) return null;
  return (
    <>
      <Btn size="sm" variant="ghost" onClick={() => setOpen(true)}>
        Remove
      </Btn>
      <Modal
        open={open}
        onClose={() => setOpen(false)}
        title={`Remove ${approval.approver?.name ?? 'approver'}?`}
        size="sm"
        footer={
          <>
            <Btn onClick={() => setOpen(false)}>Cancel</Btn>
            <Btn variant="danger" loading={remove.isPending} onClick={() => remove.mutate()}>
              Remove approver
            </Btn>
          </>
        }
      >
        <p className="mb-2 text-sm text-slate-600">Their approval is cancelled and kept in the history. The change then follows the remaining approvers; with none left it goes back to planning.</p>
        <TextArea value={reason} onChange={(e) => setReason(e.target.value)} rows={2} placeholder="Reason, e.g. left the organisation" />
      </Modal>
    </>
  );
}

function ApprovalRequest({ open, onClose, changeId, onDone }: { open: boolean; onClose: () => void; changeId: string; onDone: () => void }) {
  const agents = useAgentOptions();
  const groups = useGroupOptions();
  const [ids, setIds] = React.useState<string[]>([]);
  const [group, setGroup] = React.useState('');
  const send = useMutation({
    mutationFn: () => v2.post(`/changes/${changeId}/approvals`, { approver_ids: ids, group_id: group || undefined }),
    onSuccess: () => {
      toast.success('Approval requested');
      setIds([]);
      setGroup('');
      onClose();
      onDone();
    },
    onError: (e) => toast.error(parseApiError(e).message),
  });
  return (
    <Modal
      open={open}
      onClose={onClose}
      title="Request approval"
      footer={
        <>
          <Btn onClick={onClose}>Cancel</Btn>
          <Btn variant="primary" disabled={!ids.length && !group} loading={send.isPending} onClick={() => send.mutate()}>
            Send request
          </Btn>
        </>
      }
    >
      <div className="space-y-4">
        <p className="text-sm text-slate-600">Approvers are notified and can approve or reject from their approvals inbox. Any rejection sends the change back to planning.</p>
        <Field label="Approvers">
          <MultiSelect value={ids} onChange={setIds} options={agents} placeholder="Select people…" />
        </Field>
        <Field label="Or an entire group (e.g. Change Advisory Board)">
          <SelectBox value={group} onChange={setGroup} placeholder="—" options={groups} />
        </Field>
      </div>
    </Modal>
  );
}
