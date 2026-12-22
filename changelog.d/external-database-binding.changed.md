- Helm binds an external database to the first release that successfully
  migrates it. Upgrade the intended owner first. To share one database,
  set the same `externalDatabase.sharedId` on the owner and each additional
  release. The binding survives uninstall (#468).
