// The structured issue list (Agents §8 SHOULD: code, severity, message, path).
// The spec package's DefinitionIssue covers its own agent codes; coxswain's
// cross-registry and packaging codes extend the code set, so code is a string.
export interface Issue {
  readonly code: string;
  readonly severity: 'error' | 'warning';
  readonly message: string;
  readonly path: string;
}

export const errors = (issues: readonly Issue[]): Issue[] => issues.filter((i) => i.severity === 'error');
