// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Api } from '../api';
import type { VerificationStatus, VerificationTrigger } from '../api';
import VerificationOps from './VerificationOps';

afterEach(cleanup);

const OPEN_TRIGGER: VerificationTrigger = {
  id: 'tr-1', event: 'document.expiring', action: 'open_ekyc_session',
  subject_kind: 'MEMBER', subject_id: 'mem-1', level: 'refresh', state: 'OPEN',
  created_at: new Date(Date.now() - 2 * 3600000).toISOString(),
  detail: 'ID card expired',
};

const ACKED_TRIGGER: VerificationTrigger = {
  id: 'tr-2', event: 'member.device.changed', action: 'flag_device_review',
  subject_kind: 'MEMBER', subject_id: 'mem-2', state: 'ACKED',
  created_at: new Date(Date.now() - 26 * 3600000).toISOString(),
  acked_by: 'officer.b',
};

const SUMMARY: VerificationStatus = {
  member_id: 'mem-1',
  kyc: { state: 'DECIDED', decision: 'AUTO_APPROVE' },
  kyb: [{ employer_id: 'emp-1', name: 'Ada Ltd', status: 'VERIFIED' }],
  triggers: [OPEN_TRIGGER],
  liveness: { pairing_required: true, actions: ['WITHDRAWAL'] },
};

function fakeApi(over: Partial<Record<keyof Api, unknown>> = {}): Api {
  return {
    verificationTriggers: vi.fn(async () => ({ triggers: [OPEN_TRIGGER, ACKED_TRIGGER] })),
    verificationTriggerAck: vi.fn(async (id: string) => ({ ...OPEN_TRIGGER, id, state: 'ACKED' })),
    verificationMemberStatus: vi.fn(async () => SUMMARY),
    ...over,
  } as unknown as Api;
}

describe('VerificationOps view', () => {
  it('renders the trigger queue with humanised types, states and ages', async () => {
    render(<VerificationOps api={fakeApi()} />);
    await waitFor(() => expect(screen.getByText('mem-1')).toBeTruthy());
    expect(screen.getByText('open ekyc session')).toBeTruthy();
    expect(screen.getByText('flag device review')).toBeTruthy();
    // State badges (the filter buttons share the same labels, hence all-by).
    expect(screen.getAllByText('Open').length).toBeGreaterThan(1);
    expect(screen.getAllByText('Acknowledged').length).toBeGreaterThan(1);
    expect(screen.getByText('2h')).toBeTruthy();
    expect(screen.getByText('1d')).toBeTruthy();
    // Acked rows show who acknowledged them.
    expect(screen.getByText(/officer\.b/)).toBeTruthy();
  });

  it('filters by state through the API', async () => {
    const api = fakeApi();
    render(<VerificationOps api={api} />);
    await waitFor(() => expect(screen.getByText('mem-1')).toBeTruthy());
    fireEvent.click(screen.getByRole('button', { name: 'Open' }));
    await waitFor(() => expect(api.verificationTriggers).toHaveBeenCalledWith('OPEN'));
  });

  it('ack requires a confirm step and shows a pending state', async () => {
    const api = fakeApi();
    render(<VerificationOps api={api} />);
    await waitFor(() => expect(screen.getByText('mem-1')).toBeTruthy());

    // No ack is filed until the officer confirms in the dialog.
    fireEvent.click(screen.getByRole('button', { name: 'Ack' }));
    const dialog = screen.getByRole('alertdialog');
    expect(dialog).toBeTruthy();
    expect(api.verificationTriggerAck).not.toHaveBeenCalled();

    fireEvent.change(screen.getByLabelText('Acknowledgement note'), { target: { value: 'Doc chase scheduled' } });
    fireEvent.click(screen.getByRole('button', { name: 'Confirm ack' }));
    await waitFor(() => expect(api.verificationTriggerAck).toHaveBeenCalledWith('tr-1', 'Doc chase scheduled'));
    // Dialog closes and the queue refreshes.
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
  });

  it('opens a member verification-summary drawer from the row', async () => {
    const api = fakeApi();
    render(<VerificationOps api={api} />);
    await waitFor(() => expect(screen.getByText('mem-1')).toBeTruthy());
    fireEvent.click(screen.getByText('mem-1'));

    await waitFor(() => expect(screen.getByLabelText(/Verification summary for mem-1/)).toBeTruthy());
    await waitFor(() => expect(screen.getByText('Approved automatically')).toBeTruthy());
    expect(screen.getByText('Ada Ltd')).toBeTruthy();
    // Liveness pairing requirement is visible with the humanised action.
    expect(screen.getByText(/Required before: withdrawal/)).toBeTruthy();
    expect(api.verificationMemberStatus).toHaveBeenCalledWith('mem-1');
  });

  it('shows a human error, not a raw exception, when the queue fails', async () => {
    const api = fakeApi({
      verificationTriggers: vi.fn(async () => { throw new Error('Failed to fetch'); }),
    });
    render(<VerificationOps api={api} />);
    await waitFor(() => expect(screen.getByText(/unreachable/i)).toBeTruthy());
  });
});
