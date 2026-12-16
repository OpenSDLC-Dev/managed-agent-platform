- The cloud executor and built-in worker return numbered `read` results and
  reject output over 110,000 formatted characters. Use `view_range` to read a
  slice of a file larger than 4 MiB. The `edit` limit is unchanged (#970).
