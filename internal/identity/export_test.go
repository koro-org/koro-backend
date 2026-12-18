package identity

// ToMeDTO exposes the getMe DTO conversion to the black-box tests.
func ToMeDTO(m Me) MeDTO { return toMeDTO(m) }
