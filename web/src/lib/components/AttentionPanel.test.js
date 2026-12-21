import { describe, it, expect, afterEach, vi } from 'vitest';
import { cleanup, render, screen } from '@testing-library/svelte';
import AttentionPanel from './AttentionPanel.svelte';

const auth = vi.hoisted(() => ({ enabled: true, admin: false, editor: false }));

vi.mock('#lib/stores/authStore.svelte.js', () => ({
	authEnabled: () => auth.enabled,
	isAdmin: () => auth.admin,
	isEditor: () => auth.editor
}));

const payload = {
	analytics: { missing_language_count: 0, missing_type_count: 0, missing_tags_count: 0 },
	processingHealth: { missing_tools: 1, orphaned_batches: 0, failed_last_7d: 0 },
	reviewQueues: {
		duplicates_open_pairs: 0,
		provisional_tags: 0,
		orphaned_files: 0,
		errored_files: 0,
		trash: 0
	},
	matcherOnline: null
};

describe('AttentionPanel', () => {
	afterEach(cleanup);

	it('locks admin-only items for non-admins', () => {
		auth.enabled = true;
		auth.admin = false;
		auth.editor = false;
		render(AttentionPanel, { ...payload });

		expect(screen.queryByRole('link', { name: /Missing tools/ })).toBeNull();
		expect(screen.getByTitle(/requires admin access/)).toBeTruthy();
		expect(screen.getByText(/locked — requires admin access/)).toBeTruthy();
	});

	it('links admin-only items for admins', () => {
		auth.enabled = true;
		auth.admin = true;
		auth.editor = true;
		render(AttentionPanel, { ...payload });

		expect(screen.getByRole('link', { name: /Missing tools/ })).toBeTruthy();
	});
});
