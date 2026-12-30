package actions

// RefuseExecutorBoundCards makes the authority refuse every executor-bound card
// before it is created, decided or begun. It is set once at start, on an
// installation whose command channel cannot carry the card's command.
func (s *PostgresAuthority) RefuseExecutorBoundCards() { s.channelUnsupported = true }

func (s *PostgresAuthority) requireCommandChannel() error {
	if s.channelUnsupported {
		return RefuseAdmission(ErrCommandChannelUnsupported)
	}
	return nil
}
