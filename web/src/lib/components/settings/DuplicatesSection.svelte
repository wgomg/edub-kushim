<script>
	import Card from './Card.svelte';
	import GroupHead from './GroupHead.svelte';
	import Note from './Note.svelte';
	import Switch from './Switch.svelte';
	import UnitField from './UnitField.svelte';

	let { cfg, showHead = true } = $props();
</script>

<section id="duplicates" class="group scroll-mt-6 pb-12">
	{#if showHead}
		<GroupHead
			eyebrow="Pipeline"
			title="Duplicates"
			description="Content-similarity detection across enriched documents and the review threshold."
		/>
	{/if}

	<div class="space-y-4">
		<Card
			title="Duplicate scan"
			name="duplicate duplicates dedup similarity near-duplicate scan minhash jaccard schedule"
			description="A scheduled sweep compares every live document's extracted text against the rest, records scored candidate pairs, and leaves the review decision to the operator."
		>
			<div class="grid gap-4 sm:grid-cols-2">
				<div class="sm:col-span-2">
					<Switch
						id="duplicates-enabled"
						bind:checked={cfg.duplicates.enabled}
						label="Schedule the duplicate sweep"
						description="Runs on the queue in the background; operators can also trigger a scan on demand."
					/>
				</div>
				<UnitField
					id="duplicates-interval"
					label="Interval"
					unit="days"
					type="number"
					inputmode="numeric"
					min="1"
					bind:value={cfg.duplicates.interval}
				/>
				<UnitField
					id="duplicates-time"
					label="Preferred time"
					mono
					placeholder="03:00"
					pattern="([01][0-9]|2[0-3]):[0-5][0-9]"
					hint="HH:MM, 24-hour."
					bind:value={cfg.duplicates.time}
				/>
			</div>
		</Card>

		<Card
			title="Review threshold"
			name="threshold jaccard similarity score candidate pairs"
			description="The minimum exact shingle Jaccard a fuzzy candidate pair must reach to be recorded for review."
		>
			<div class="grid gap-4 sm:grid-cols-2">
				<UnitField
					id="duplicates-threshold"
					label="Minimum Jaccard similarity"
					type="number"
					inputmode="decimal"
					min="0"
					max="1"
					step="0.05"
					hint="Between 0 and 1; defaults to 0.50."
					bind:value={cfg.duplicates.threshold}
				/>
			</div>
			<div class="mt-4">
				<Note variant="info">
					Exact duplicates (same checksum or identical extracted text) are always recorded; the
					threshold only gates fuzzy matches found through the content-similarity signature.
				</Note>
			</div>
		</Card>
	</div>
</section>
