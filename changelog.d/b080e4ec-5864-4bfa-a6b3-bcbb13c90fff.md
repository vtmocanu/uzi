### Fixed

- **Automation DMs re-check the Slack link after reading notification preferences (#4909).**
  The final delivery check now runs after the preference read, so an unlink saved while uzi reads an owner's preferences is seen by that check: the automation DM is not posted, and a durable notice is handled as for any owner without a Slack link. An owner whose unlink is saved after that check starts may still receive it.
