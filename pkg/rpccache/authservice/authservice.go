package authservice

import (
	"context"

	"github.com/PaperMan11/goim/pkg/cachex"
	pbauth "github.com/PaperMan11/goim/pkg/protocol/auth"
	"github.com/PaperMan11/goim/pkg/rpcclient/authservice"
	"google.golang.org/grpc"
)

type AuthServiceWrapperCache interface {
	authservice.AuthService
	GetExistingUserTokens(ctx context.Context, userID string, platformID int32) (map[string]int32, error)
}

type AuthService struct {
	authservice.AuthService
	cache cachex.Cache
}

func NewAuthServiceWrapperCache(authService authservice.AuthService, cache cachex.Cache, enableCache bool) AuthServiceWrapperCache {
	if !enableCache || cache == nil {
		return &AuthService{
			AuthService: authService,
			cache:       nil,
		}
	}
	return &AuthService{
		AuthService: authService,
		cache:       cache,
	}
}

func (s *AuthService) ForceLogout(ctx context.Context, in *pbauth.ForceLogoutReq, opts ...grpc.CallOption) (*pbauth.ForceLogoutResp, error) {
	if s.cache != nil && in.UserID != "" {
		key := cachex.UserTokensKey(in.UserID, in.PlatformID)
		s.cache.Invalidate(ctx, cachex.EntityUser, []string{key})
	}
	return s.AuthService.ForceLogout(ctx, in, opts...)
}

func (s *AuthService) GetExistingUserTokens(ctx context.Context, userID string, platformID int32) (map[string]int32, error) {
	fetch := func() (map[string]int32, error) {
		resp, err := s.AuthService.GetExistingToken(ctx, &pbauth.GetExistingTokenReq{
			UserID:     userID,
			PlatformID: platformID,
		})
		if err != nil {
			return nil, err
		}

		tokens := make(map[string]int32)
		for token, state := range resp.TokenStates {
			tokens[token] = state
		}
		return tokens, nil
	}

	if s.cache == nil {
		return fetch()
	}

	key := cachex.UserTokensKey(userID, platformID)
	tokens, err := s.cache.Take(ctx, cachex.MethodAuthGetExistingUserTokens, key, cachex.EntityUser, func() (any, error) {
		return fetch()
	})
	if err != nil {
		return nil, err
	}

	return tokens.(map[string]int32), nil
}
