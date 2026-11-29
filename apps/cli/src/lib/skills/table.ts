export const SKILL_CAPABILITIES = [
  'coding', 'creative_synthesis', 'instruction_following',
  'math_reasoning', 'planning_agentic', 'world_knowledge',
] as const;
export const SKILL_TABLE_HEADER = ['model', ...SKILL_CAPABILITIES] as const;
export interface SkillTableRecord { model: string; skill_vector: number[]; }

/** Parse the complete published table. Any malformed row invalidates the table. */
export function parseSkillTableCsv(input: string): Map<string, SkillTableRecord> {
  const lines = input.replace(/^\uFEFF/, '').split(/\r?\n/);
  if (lines.at(-1) === '') lines.pop();
  if (lines.length < 2) throw new Error('skill table contains no records');
  const header = lines[0].split(',');
  if (header.length !== SKILL_TABLE_HEADER.length || header.some((value, i) => value !== SKILL_TABLE_HEADER[i]))
    throw new Error(`invalid skill table header (expected ${SKILL_TABLE_HEADER.join(',')})`);
  const records = new Map<string, SkillTableRecord>();
  for (let row = 1; row < lines.length; row++) {
    const fields = lines[row].split(',');
    // The model id may itself contain commas (e.g. unquoted variant suffixes
    // in parentheses); the skill vector is always the last 6 numeric fields.
    if (fields.length < SKILL_TABLE_HEADER.length) throw new Error(`invalid skill table row ${row + 1}`);
    const skillFields = fields.slice(-SKILL_CAPABILITIES.length);
    let model = fields.slice(0, fields.length - SKILL_CAPABILITIES.length).join(',').trim();
    if (model.length >= 2 && model.startsWith('"') && model.endsWith('"')) model = model.slice(1, -1);
    if (!model) throw new Error(`empty model id at row ${row + 1}`);
    if (records.has(model)) throw new Error(`duplicate model id '${model}'`);
    const skill_vector = skillFields.map((field) => Number(field.trim()));
    if (skillFields.some((field) => !field.trim()) || skill_vector.some((value) => !Number.isFinite(value) || value < 0 || value > 1))
      throw new Error(`invalid skill vector for '${model}' (values must be finite and in [0, 1])`);
    records.set(model, { model, skill_vector });
  }
  return records;
}

export const SYSTEMONE_CAPABILITIES = ['instruction_following', 'coding', 'math_reasoning', 'world_knowledge', 'planning_agentic', 'creative_synthesis'] as const;

/**
 * The all-0.5 vector a picker or an uncalibrated source emits when a model has
 * no measured coordinates. It is not a capability estimate, so it must never
 * be treated as one: two such vectors give the router identical distances and
 * every call ties on pool order. Consumers use this to detect (and refuse)
 * placeholders instead of routing on them.
 */
export function isNeutralSkillVector(vector: readonly number[] | undefined | null): boolean {
  if (!Array.isArray(vector) || vector.length === 0) return false;
  return vector.every((value) => Math.abs(value - 0.5) < 1e-9);
}

/** Published CSV columns retain their historical order; profiles declare their own order. */
export function skillVectorInOrder(record: SkillTableRecord, capabilities: readonly string[]): number[] {
  if (capabilities.length !== 6 || new Set(capabilities).size !== 6) throw new Error('Invalid SystemOne dimensions');
  return capabilities.map((name) => {
    const index = (SKILL_CAPABILITIES as readonly string[]).indexOf(name);
    if (index < 0) throw new Error(`Unknown SystemOne dimension: ${name}`);
    return record.skill_vector[index];
  });
}
