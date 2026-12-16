// One vocabulary for the pair judge's typed relations, shared by the review surface's pair-relation
// pill and its help panel so a backend relation value is named in one place instead of inlined strings
export const pairRelations = {
	sameConcept: 'same_concept',
	nearSynonym: 'near_synonym',
	distinct: 'distinct'
};

const pairRelationLabels = {
	[pairRelations.sameConcept]: 'same concept',
	[pairRelations.nearSynonym]: 'near synonym',
	[pairRelations.distinct]: 'distinct'
};

export function pairRelationLabel(relation) {
	return pairRelationLabels[relation] ?? relation ?? '';
}
