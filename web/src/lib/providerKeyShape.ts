// The copy for a provider key that up-to-date workers refuse to use for cross-checks (PRD #4322
// D38). The server sends one of two constants in key_shape_warning on a key save or Test; this is
// a closed switch over them. Any other value, including one a newer server adds, maps to null, so
// nothing renders and the raw value never reaches the page (or a URL, or storage).
//
// The caller passes `name` already sanitized (sanitizeLabel): it is an untrusted provider name.
// "user" is the Settings provider row; "organization" is the admin organization-key panel, whose
// remedy is to replace the key on that same page. "staged-organization" describes the key shape
// for a staged Codex definition whose Test can report the advisory before any recipient can use it.

export function keyShapeWarningText(
  value: unknown,
  opts: { name: string; scope: "user" | "organization" | "staged-organization" },
): string | null {
  const { name } = opts;
  if (opts.scope === "staged-organization") {
    switch (value) {
      case "structural_character":
        return `Cross-check key-shape warning for ${name}. This organization key contains a quote, backslash, comma, colon, bracket or brace. Replace it on this page with a key without those characters.`;
      case "number_only":
        return `Cross-check key-shape warning for ${name}. This organization key is made only of number characters (digits, ., e, E, + or -). Replace it on this page with a key that also has other characters.`;
      default:
        return null;
    }
  }
  if (opts.scope === "organization") {
    switch (value) {
      case "structural_character":
        return `Up-to-date workers refuse cross-checks on ${name} with this organization key: it contains a quote, backslash, comma, colon, bracket or brace. Runs, the judge, jobs and chat still use it. To use it for cross-check, replace the organization key on this page.`;
      case "number_only":
        return `Up-to-date workers refuse cross-checks on ${name} with this organization key: it is made only of number characters (digits, ., e, E, + or -). Runs, the judge, jobs and chat still use it. To use it for cross-check, replace the organization key on this page.`;
      default:
        return null;
    }
  }
  switch (value) {
    case "structural_character":
      return `Up-to-date workers refuse cross-checks on ${name} with this key: it contains a quote, backslash, comma, colon, bracket or brace. Runs, the judge, jobs and chat still use it. To use cross-check on this provider, replace the key with one without those characters.`;
    case "number_only":
      return `Up-to-date workers refuse cross-checks on ${name} with this key: it is made only of number characters (digits, ., e, E, + or -). Runs, the judge, jobs and chat still use it. To use cross-check on this provider, replace the key with one that also has other characters.`;
    default:
      return null;
  }
}
