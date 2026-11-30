import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import CoverageReview from './CoverageReview.svelte';

const { auditFlags } = vi.hoisted(() => ({ auditFlags: vi.fn() }));

vi.mock('$app/state', () => ({
	page: { url: { searchParams: new URLSearchParams(), pathname: '/tags', hash: '' } }
}));
vi.mock('$app/navigation', () => ({ goto: vi.fn() }));
vi.mock('$app/paths', () => ({
	resolve: (path) => (String(path).startsWith('/') ? path : `/${path}`)
}));
vi.mock('#lib/api.js', () => ({
	api: {
		tags: {
			auditFlags,
			reevaluateAudit: vi.fn(),
			applyAuditFlag: vi.fn(),
			dismissAuditFlag: vi.fn(),
			createValue: vi.fn()
		}
	}
}));
vi.mock('#lib/stores/confirmStore.svelte.js', () => ({ confirmStore: { confirm: vi.fn() } }));
vi.mock('#lib/stores/toastStore.svelte.js', () => ({
	toastStore: { success: vi.fn(), error: vi.fn() }
}));

function flag(overrides = {}) {
	return {
		id: 1,
		document_id: 42,
		document_uuid: 'doc-uuid-1234',
		document_title: 'Coverage doc',
		tag_name: 'missing topic',
		class: 'missing',
		source: 'trigger',
		provisional: false,
		created_at: '2026-09-01T00:00:00Z',
		...overrides
	};
}

describe('CoverageReview', () => {
	beforeEach(() => auditFlags.mockReset());

	it('links the flagged document title to its detail page by public uuid', async () => {
		auditFlags.mockResolvedValue({ results: [flag()], total: 1 });

		render(CoverageReview);

		const link = await screen.findByRole('link', { name: 'Coverage doc' });
		expect(link.getAttribute('href')).toBe('/documents/doc-uuid-1234');
	});

	it('pages forward and back with the pager buttons', async () => {
		auditFlags.mockImplementation((_limit, offset) =>
			Promise.resolve({
				results: [
					flag({
						id: offset === 0 ? 101 : 102,
						document_title: offset === 0 ? 'first flagged doc' : 'second flagged doc'
					})
				],
				total: 51
			})
		);

		render(CoverageReview);
		expect(await screen.findByRole('link', { name: 'first flagged doc' })).toBeTruthy();
		expect(screen.getByRole('button', { name: 'Prev' }).disabled).toBe(true);
		expect(screen.getByRole('combobox', { name: /per page/i }).value).toBe('25');

		await fireEvent.click(screen.getByRole('button', { name: 'Next' }));

		expect(await screen.findByRole('link', { name: 'second flagged doc' })).toBeTruthy();
		expect(auditFlags).toHaveBeenLastCalledWith(25, 25, '', expect.anything());
		expect(
			screen.getByRole('button', { name: 'Prev' }).disabled,
			'Prev must enable on page 2'
		).toBe(false);
		expect(screen.getByText(/page 2 of 3/)).toBeTruthy();

		await fireEvent.click(screen.getByRole('button', { name: 'Prev' }));

		expect(await screen.findByRole('link', { name: 'first flagged doc' })).toBeTruthy();
		expect(auditFlags).toHaveBeenLastCalledWith(25, 0, '', expect.anything());
		expect(screen.getByRole('button', { name: 'Prev' }).disabled).toBe(true);
	});

	it('forwards the filter input to the audit API', async () => {
		auditFlags.mockResolvedValue({ results: [flag()], total: 1 });

		render(CoverageReview);
		const input = await screen.findByPlaceholderText('Filter coverage flags…');
		await fireEvent.input(input, { target: { value: 'missing' } });
		await fireEvent.blur(input);

		await waitFor(() =>
			expect(auditFlags).toHaveBeenLastCalledWith(25, 0, 'missing', expect.anything())
		);
	});
});
