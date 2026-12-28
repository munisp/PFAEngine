// @vitest-environment jsdom
import { cleanup, render, screen, fireEvent } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import SectionBoundary from './SectionBoundary';

function Boom(): never { throw new Error('unexpected shape'); }

describe('SectionBoundary', () => {
  afterEach(() => { cleanup(); vi.restoreAllMocks(); });
  it('shows a plain message instead of blanking the portal when a section crashes', () => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
    render(<div><nav>side nav</nav><SectionBoundary name="Funds"><Boom /></SectionBoundary></div>);
    expect(screen.getByRole('alert').textContent).toContain('Funds could not be shown.');
    expect(screen.getByText('side nav')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Try again' })).toBeTruthy();
  });
  it('renders children untouched when nothing fails', () => {
    render(<SectionBoundary name="Funds"><p>fine</p></SectionBoundary>);
    expect(screen.getByText('fine')).toBeTruthy();
    fireEvent.click(screen.getByText('fine'));
  });
});
