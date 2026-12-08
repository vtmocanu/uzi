### Fixed

- **Automation DMs re-check the Slack link after reading notification preferences (#4909).**
  The final delivery check now runs after the preference read, so an unlink saved while uzi reads an owner's preferences stops the automation DM and a durable notice is settled instead; an owner whose unlink is saved after that check starts can still receive it.
