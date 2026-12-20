<script>
	import DuplicatesSection from '#lib/components/settings/DuplicatesSection.svelte';
	import { settingsStore } from '#lib/stores/settingsStore.svelte.js';
</script>

<div class="mb-5 max-w-3xl">
	<p class="font-mono text-[0.625rem] font-semibold tracking-[0.14em] text-gold-500 uppercase">
		Pipeline · Stage 5
	</p>
	<h1 class="mt-1 text-[1.625rem] font-semibold tracking-[-0.01em] text-parchment-200">
		Duplicates
	</h1>
	<p class="mt-1.5 text-parchment-500">
		When the content-similarity duplicate sweep runs, and how similar a fuzzy candidate pair must be
		to reach review.
	</p>
</div>

<h2 class="sr-only">Duplicates Settings</h2>

<DuplicatesSection cfg={settingsStore.cfg} showHead={false} />
