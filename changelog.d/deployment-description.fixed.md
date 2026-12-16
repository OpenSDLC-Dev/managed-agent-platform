- Deployment descriptions preserve an explicit empty string. Omitted descriptions
  and legacy empty values still return `null` (#78). Wait until all control planes
  are upgraded before editing descriptions. Avoid these edits during rollback.
  A `null` saved by an older server can reappear as an empty string on upgrade.
