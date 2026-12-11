package dto

type SignupRequest struct {
	FullName          string `json:"full_name" binding:"required"`
	Email             string `json:"email" binding:"required,email"`
	Mobile            string `json:"mobile" binding:"required"`
	CountryCode       string `json:"country_code"`
	Region            string `json:"region"`
	PreferredCurrency string `json:"preferred_currency"`
}

type CheckEmailRequest struct {
	Email string `json:"email" binding:"required,email"`
}

type CheckMobileRequest struct {
	Mobile      string `json:"mobile" binding:"required"`
	CountryCode string `json:"country_code"`
	Region      string `json:"region"`
}

type GoogleAuthRequest struct {
	IDToken string `json:"id_token" binding:"required"`
}

type CompleteGoogleSignupRequest struct {
	GoogleID          string `json:"google_id" binding:"required"`
	Email             string `json:"email" binding:"required,email"`
	FullName          string `json:"full_name" binding:"required"`
	Mobile            string `json:"mobile" binding:"required"`
	CountryCode       string `json:"country_code"`
	Region            string `json:"region"`
	MPIN              string `json:"mpin" binding:"omitempty,len=4,numeric"`
	PreferredCurrency string `json:"preferred_currency"`
}

type SignupVerifyRequest struct {
	Email string `json:"email" binding:"required,email"`
	OTP   string `json:"otp" binding:"required,len=6"`
}

type LoginRequest struct {
	Email string `json:"email" binding:"required,email"`
}

type LoginVerifyRequest struct {
	Email string `json:"email" binding:"required,email"`
	OTP   string `json:"otp" binding:"required,len=6"`
}

// SetMPINRequest sets the MPIN for the *authenticated* caller. Email is accepted
// for backwards compatibility with older clients but is deliberately ignored:
// the target account is taken from the JWT, never from the request body.
type SetMPINRequest struct {
	Email string `json:"email"`
	MPIN  string `json:"mpin" binding:"required,len=4,numeric"`
}

type VerifyMPINRequest struct {
	Email string `json:"email" binding:"required,email"`
	MPIN  string `json:"mpin" binding:"required,len=4,numeric"`
}

type RefreshTokenRequest struct {
	RefreshToken string `json:"refresh_token" binding:"required"`
}

