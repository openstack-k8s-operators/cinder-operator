/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package functional

import (
	"errors"
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2" //revive:disable:dot-imports
	. "github.com/onsi/gomega"    //revive:disable:dot-imports
	"gopkg.in/ini.v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	//revive:disable-next-line:dot-imports
	. "github.com/openstack-k8s-operators/lib-common/modules/common/test/helpers"

	corev1 "k8s.io/api/core/v1"
	k8s_errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	cinderv1 "github.com/openstack-k8s-operators/cinder-operator/api/v1beta1"
	"github.com/openstack-k8s-operators/cinder-operator/internal/cinder"
	memcachedv1 "github.com/openstack-k8s-operators/infra-operator/apis/memcached/v1beta1"
	topologyv1 "github.com/openstack-k8s-operators/infra-operator/apis/topology/v1beta1"
	keystonev1 "github.com/openstack-k8s-operators/keystone-operator/api/v1beta1"
	"github.com/openstack-k8s-operators/lib-common/modules/common/clusterdns"
	condition "github.com/openstack-k8s-operators/lib-common/modules/common/condition"
	commonservice "github.com/openstack-k8s-operators/lib-common/modules/common/service"
	util "github.com/openstack-k8s-operators/lib-common/modules/common/util"
	mariadb_test "github.com/openstack-k8s-operators/mariadb-operator/api/test/helpers"
	mariadbv1 "github.com/openstack-k8s-operators/mariadb-operator/api/v1beta1"
)

var _ = Describe("Cinder controller", func() {
	var memcachedSpec memcachedv1.MemcachedSpec

	BeforeEach(func() {
		// lib-common uses OPERATOR_TEMPLATES env var to locate the "templates"
		// directory of the operator. We need to set them othervise lib-common
		// will fail to generate the ConfigMap as it does not find common.sh
		err := os.Setenv("OPERATOR_TEMPLATES", "../../templates")
		Expect(err).NotTo(HaveOccurred())

		memcachedSpec = memcachedv1.MemcachedSpec{
			MemcachedSpecCore: memcachedv1.MemcachedSpecCore{
				Replicas: ptr.To(int32(3)),
			},
		}
	})

	When("Cinder CR instance is created with an invalid password", func() {
		BeforeEach(func() {
			DeferCleanup(k8sClient.Delete, ctx,
				CreateCinderInvalidSecret(cinderName.Namespace, cinderTest.CinderInvalidSecretName))
			spec := GetCinderEmptySpec()
			spec["secret"] = cinderTest.CinderInvalidSecretName
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))

			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
		})
		It("rejects the password and reports InputReadyCondition as False", func() {
			expectedErrMsg := "Input data error occurred password does not meet the requirements"
			th.ExpectConditionWithDetails(
				cinderName,
				ConditionGetterFunc(CinderConditionGetter),
				condition.InputReadyCondition,
				corev1.ConditionFalse,
				condition.ErrorReason,
				expectedErrMsg,
			)
		})
	})

	When("Cinder CR instance is created", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
		})
		It("initializes the status fields", func() {
			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderName)
				g.Expect(cinder.Status.Conditions).To(HaveLen(17))

				g.Expect(cinder.Status.DatabaseHostname).To(Equal(""))
			}, timeout*2, interval).Should(Succeed())
		})
		It("is not Ready", func() {
			th.ExpectCondition(
				cinderTest.Instance,
				ConditionGetterFunc(CinderConditionGetter),
				condition.ReadyCondition,
				corev1.ConditionFalse,
			)
		})
		It("should have the Spec fields initialized", func() {
			Cinder := GetCinder(cinderTest.Instance)
			Expect(Cinder.Spec.DatabaseInstance).Should(Equal("openstack"))
			Expect(Cinder.Spec.DatabaseAccount).Should(Equal(cinderTest.CinderDataBaseAccount))
			Expect(Cinder.Spec.MemcachedInstance).Should(Equal(cinderTest.MemcachedInstance))
			Expect(Cinder.Spec.MessagingBus.Cluster).Should(Equal(cinderTest.RabbitmqClusterName))
			Expect(Cinder.Spec.ServiceUser).Should(Equal(cinderTest.CinderServiceUser))
		})
		It("should have the Status fields initialized", func() {
			Cinder := GetCinder(cinderTest.Instance)
			Expect(Cinder.Status.Hash).To(BeEmpty())
			Expect(Cinder.Status.DatabaseHostname).To(Equal(""))
			Expect(Cinder.Status.TransportURLSecret).To(Equal(""))
			Expect(Cinder.Status.CinderAPIReadyCount).To(Equal(int32(0)))
			Expect(Cinder.Status.CinderBackupReadyCount).To(Equal(int32(0)))
			Expect(Cinder.Status.CinderBackupsReadyCounts).To(BeNil())
			Expect(Cinder.Status.CinderSchedulerReadyCount).To(Equal(int32(0)))
			Expect(Cinder.Status.CinderVolumesReadyCounts["volume1"]).To(Equal(int32(0)))
			Expect(Cinder.Status.CinderVolumesReadyCounts["volume2"]).To(Equal(int32(0)))
		})
		It("should have Unknown Conditions initialized", func() {
			for _, cond := range []condition.Type{
				condition.CronJobReadyCondition,
				condition.DBReadyCondition,
				condition.DBSyncReadyCondition,
				condition.InputReadyCondition,
				condition.MemcachedReadyCondition,
				cinderv1.CinderAPIReadyCondition,
				cinderv1.CinderBackupReadyCondition,
				cinderv1.CinderSchedulerReadyCondition,
				cinderv1.CinderVolumeReadyCondition,
			} {
				th.ExpectCondition(
					cinderTest.Cinder,
					ConditionGetterFunc(CinderConditionGetter),
					cond,
					corev1.ConditionUnknown,
				)
			}
		})
		It("should have a finalizer", func() {
			// the reconciler loop adds the finalizer so we have to wait for
			// it to run
			Eventually(func() []string {
				return GetCinder(cinderTest.Instance).Finalizers
			}, timeout, interval).Should(ContainElement("openstack.org/cinder"))
		})
		It("creates service account, role and rolebinding", func() {
			th.ExpectCondition(
				cinderName,
				ConditionGetterFunc(CinderConditionGetter),
				condition.ServiceAccountReadyCondition,
				corev1.ConditionTrue,
			)
			th.ExpectCondition(
				cinderName,
				ConditionGetterFunc(CinderConditionGetter),
				condition.RoleReadyCondition,
				corev1.ConditionTrue,
			)
			role := th.GetRole(cinderTest.CinderRole)
			Expect(role.Rules).To(HaveLen(1))
			Expect(role.Rules[0].Resources).To(Equal([]string{"securitycontextconstraints"}))

			th.ExpectCondition(
				cinderName,
				ConditionGetterFunc(CinderConditionGetter),
				condition.RoleBindingReadyCondition,
				corev1.ConditionTrue,
			)

			sa := th.GetServiceAccount(cinderTest.CinderSA)

			binding := th.GetRoleBinding(cinderTest.CinderRoleBinding)
			Expect(binding.Subjects).To(HaveLen(1))
			Expect(binding.RoleRef.Name).To(Equal(role.Name))
			Expect(binding.Subjects[0].Name).To(Equal(sa.Name))
		})
	})
	When("Cinder DB is created", func() {
		BeforeEach(func() {
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(namespace))
		})
		It("Should set DBReady Condition and set DatabaseHostname Status when DB is Created", func() {
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			Cinder := GetCinder(cinderTest.Instance)
			Expect(Cinder.Status.DatabaseHostname).To(Equal(fmt.Sprintf("hostname-for-openstack.%s.svc", namespace)))
			th.ExpectCondition(
				cinderName,
				ConditionGetterFunc(CinderConditionGetter),
				condition.DBReadyCondition,
				corev1.ConditionTrue,
			)
		})
		It("Should fail if db-sync job fails when DB is Created", func() {
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobFailure(cinderTest.CinderDBSync)
			th.ExpectCondition(
				cinderTest.Instance,
				ConditionGetterFunc(CinderConditionGetter),
				condition.DBReadyCondition,
				corev1.ConditionTrue,
			)
			th.ExpectCondition(
				cinderTest.Instance,
				ConditionGetterFunc(CinderConditionGetter),
				condition.DBSyncReadyCondition,
				corev1.ConditionFalse,
			)
		})
		It("Should fail if online-data-migrations job fails when DB is Created", func() {
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobFailure(cinderTest.CinderOnlineDataMigration)
			th.ExpectCondition(
				cinderTest.Instance,
				ConditionGetterFunc(CinderConditionGetter),
				cinderv1.OnlineDataMigrationReadyCondition,
				corev1.ConditionFalse,
			)
		})
		It("Does not create CinderAPI", func() {
			CinderAPINotExists(cinderTest.Instance)
		})
		It("Does not create CinderScheduler", func() {
			CinderSchedulerNotExists(cinderTest.Instance)
		})
		It("Does not create CinderVolume", func() {
			CinderVolumeNotExists(cinderTest.Instance)
		})
	})
	When("Both TransportURL secret and osp-secret are available with MTLS memcached", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(mariadb.DeleteDBService, mariadb.CreateDBService(
				cinderTest.Instance.Namespace,
				GetCinder(cinderName).Spec.DatabaseInstance,
				corev1.ServiceSpec{
					Ports: []corev1.ServicePort{{Port: 3306}},
				},
			),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMTLSMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMTLSMemcachedReady(cinderTest.CinderMemcached)
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})
		It("configures keystone_authtoken memcached with TLS and MTLS", func() {
			keystoneAPI := keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPI)

			th.ExpectCondition(
				cinderTest.Instance,
				ConditionGetterFunc(CinderConditionGetter),
				condition.ServiceConfigReadyCondition,
				corev1.ConditionTrue,
			)

			configData := string(th.GetSecret(cinderTest.CinderConfigSecret).Data["00-global-defaults.conf"])
			memcachedInstance := infra.GetMemcached(cinderTest.CinderMemcached)

			// With TLS the TLS-listener server list is used and memcache TLS is
			// enabled; MTLS adds the client cert files.
			Expect(configData).Should(
				ContainSubstring(fmt.Sprintf("memcached_servers = %s", memcachedInstance.GetMemcachedServerListString())))
			Expect(configData).Should(ContainSubstring("memcache_tls_enabled = true"))
			Expect(configData).Should(ContainSubstring("memcache_tls_certfile ="))
			Expect(configData).Should(ContainSubstring("memcache_tls_keyfile ="))
			Expect(configData).Should(ContainSubstring("memcache_tls_cafile ="))
		})
	})
	When("Both TransportURL secret and osp-secret are available", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(mariadb.DeleteDBService, mariadb.CreateDBService(
				cinderTest.Instance.Namespace,
				GetCinder(cinderName).Spec.DatabaseInstance,
				corev1.ServiceSpec{
					Ports: []corev1.ServicePort{{Port: 3306}},
				},
			),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, "memcached", memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})
		It("should create config-data and scripts ConfigMaps", func() {
			keystoneAPI := keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPI)
			cf := th.GetSecret(cinderTest.CinderConfigSecret)
			Expect(cf).ShouldNot(BeNil())
			conf := cf.Data[cinder.MyCnfFileName]
			Expect(conf).To(
				ContainSubstring("[client]\nssl=0"))
			Eventually(func() corev1.Secret {
				return th.GetSecret(cinderTest.CinderConfigScripts)
			}, timeout, interval).ShouldNot(BeNil())
		})
		It("configures keystone_authtoken memcached without TLS", func() {
			keystoneAPI := keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPI)

			th.ExpectCondition(
				cinderTest.Instance,
				ConditionGetterFunc(CinderConditionGetter),
				condition.ServiceConfigReadyCondition,
				corev1.ConditionTrue,
			)

			configData := string(th.GetSecret(cinderTest.CinderConfigSecret).Data["00-global-defaults.conf"])
			memcachedInstance := infra.GetMemcached(cinderTest.CinderMemcached)

			// Without TLS the inet-prefixed server list must be used (IPv6
			// correctness) and no memcache TLS settings must be emitted.
			Expect(configData).Should(
				ContainSubstring(fmt.Sprintf("memcached_servers = %s", memcachedInstance.GetMemcachedServerListWithInetString())))
			Expect(configData).ShouldNot(ContainSubstring("memcache_tls_enabled = true"))
			Expect(configData).ShouldNot(ContainSubstring("memcache_tls_certfile"))
			Expect(configData).ShouldNot(ContainSubstring("memcache_tls_keyfile"))
			Expect(configData).ShouldNot(ContainSubstring("memcache_tls_cafile"))
		})
		It("includes region_name in config when KeystoneAPI has region set", func() {
			const testRegion = "regionTwo"
			// Create and update KeystoneAPI with region in status
			keystoneAPIName := keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPIName)
			keystoneAPI := keystone.GetKeystoneAPI(keystoneAPIName)
			keystoneAPI.Status.Region = testRegion
			keystoneAPI.Status.APIEndpoints = map[string]string{
				"internal": "http://keystone-internal-openstack.testing",
				"public":   "http://keystone-public-openstack.testing",
			}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Status().Update(ctx, keystoneAPI.DeepCopy())).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			// Trigger reconciliation
			th.ExpectCondition(
				cinderTest.Instance,
				ConditionGetterFunc(CinderConditionGetter),
				condition.ServiceConfigReadyCondition,
				corev1.ConditionTrue,
			)

			configSecret := th.GetSecret(cinderTest.CinderConfigSecret)
			Expect(configSecret).ShouldNot(BeNil())
			Expect(configSecret.Data).Should(HaveKey("00-global-defaults.conf"))
			configData := string(configSecret.Data["00-global-defaults.conf"])

			// Parse the INI file to properly access sections
			cfg, err := ini.Load([]byte(configData))
			Expect(err).ShouldNot(HaveOccurred(), "Should be able to parse config as INI")

			// Verify region_name and service_type in [keystone_authtoken]
			section := cfg.Section("keystone_authtoken")
			Expect(section).ShouldNot(BeNil(), "Should find [keystone_authtoken] section")
			Expect(section.Key("region_name").String()).Should(Equal(testRegion))
			Expect(section.Key("service_type").String()).Should(Equal("volumev3"))

			// Verify region_name in [nova]
			section = cfg.Section("nova")
			Expect(section).ShouldNot(BeNil(), "Should find [nova] section")
			Expect(section.Key("region_name").String()).Should(Equal(testRegion))

			// Verify barbican_region_name in [barbican]
			section = cfg.Section("barbican")
			Expect(section).ShouldNot(BeNil(), "Should find [barbican] section")
			Expect(section.Key("barbican_region_name").String()).Should(Equal(testRegion))
		})
	})
	When("Cinder CR is created without container images defined", func() {
		BeforeEach(func() {
			// CinderEmptySpec is used to provide a standard Cinder CR where no
			// field is customized
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetCinderEmptySpec()))
		})
		It("has the expected container image defaults", func() {
			cinderDefault := GetCinder(cinderTest.Instance)
			Expect(cinderDefault.Spec.CinderAPI.ContainerImage).To(Equal(util.GetEnvVar("RELATED_IMAGE_CINDER_API_IMAGE_URL_DEFAULT", cinderv1.CinderAPIContainerImage)))
			Expect(cinderDefault.Spec.CinderScheduler.ContainerImage).To(Equal(util.GetEnvVar("RELATED_IMAGE_CINDER_SCHEDULER_IMAGE_URL_DEFAULT", cinderv1.CinderSchedulerContainerImage)))
			for _, volume := range cinderDefault.Spec.CinderVolumes {
				Expect(volume.ContainerImage).To(Equal(util.GetEnvVar("RELATED_IMAGE_CINDER_VOLUME_IMAGE_URL_DEFAULT", cinderv1.CinderVolumeContainerImage)))
			}
		})
	})
	When("All the Resources are ready", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(th.DeleteInstance, CreateCinderAPI(cinderTest.Instance, GetDefaultCinderAPISpec()))
			DeferCleanup(th.DeleteInstance, CreateCinderScheduler(cinderTest.Instance, GetDefaultCinderSchedulerSpec()))
			DeferCleanup(th.DeleteInstance, CreateCinderVolume(cinderTest.Instance, GetDefaultCinderVolumeSpec()))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderName).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})
		It("Creates CinderAPI", func() {
			CinderAPIExists(cinderTest.Instance)
		})
		It("Creates CinderScheduler", func() {
			CinderSchedulerExists(cinderTest.Instance)
		})
		It("Creates CinderVolume", func() {
			CinderVolumeExists(cinderTest.Instance)
		})
		It("Assert Services are created", func() {
			th.AssertServiceExists(cinderTest.CinderServicePublic)
			th.AssertServiceExists(cinderTest.CinderServiceInternal)
		})
		It("Creates the db-purge CronJob with the webhook defaults", func() {
			Eventually(func(g Gomega) {
				cronJob := GetCronJob(cinderTest.CinderDBPurge)
				g.Expect(cronJob.Spec.Schedule).To(Equal(cinderv1.DBPurgeDefaultSchedule))
				g.Expect(cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args).To(
					ContainElement(ContainSubstring(fmt.Sprintf("db purge %d", cinderv1.DBPurgeDefaultAge))))
			}, timeout, interval).Should(Succeed())
		})
	})
	Context("Cinder is fully deployed", func() {
		keystoneAPIName := types.NamespacedName{}
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(th.DeleteInstance, CreateCinderAPI(cinderTest.Instance, GetDefaultCinderAPISpec()))
			DeferCleanup(th.DeleteInstance, CreateCinderScheduler(cinderTest.Instance, GetDefaultCinderSchedulerSpec()))
			DeferCleanup(th.DeleteInstance, CreateCinderVolume(cinderTest.Instance, GetDefaultCinderVolumeSpec()))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderName).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			keystoneAPIName = keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPIName)
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})

		It("updates the KeystoneAuthURL if keystone internal endpoint changes", func() {
			newInternalEndpoint := "https://keystone-internal"

			keystone.UpdateKeystoneAPIEndpoint(keystoneAPIName, "internal", newInternalEndpoint)
			logger.Info("Reconfigured")

			Eventually(func(g Gomega) {
				confSecret := th.GetSecret(cinderTest.CinderConfigSecret)
				g.Expect(confSecret).ShouldNot(BeNil())

				conf := confSecret.Data["00-global-defaults.conf"]
				g.Expect(string(conf)).Should(
					ContainSubstring("auth_url = %s", newInternalEndpoint))
			}, timeout, interval).Should(Succeed())

		})
	})
	When("Cinder CR instance is deleted", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
		})
		It("removes the finalizers from the Cinder DB", func() {
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)

			mDB := mariadb.GetMariaDBDatabase(cinderTest.Database)
			Expect(mDB.Finalizers).To(ContainElement("openstack.org/cinder"))

			th.DeleteInstance(GetCinder(cinderTest.Instance))

			mDB = mariadb.GetMariaDBDatabase(cinderTest.Database)
			Expect(mDB.Finalizers).NotTo(ContainElement("openstack.org/cinder"))
		})
	})
	When("Cinder CR instance is built with NAD", func() {
		BeforeEach(func() {
			nad := th.CreateNetworkAttachmentDefinition(cinderTest.InternalAPINAD)
			DeferCleanup(th.DeleteInstance, nad)
			serviceOverride := map[string]any{}
			serviceOverride["internal"] = map[string]any{
				"metadata": map[string]map[string]string{
					"annotations": {
						"metallb.universe.tf/address-pool":     "osp-internalapi",
						"metallb.universe.tf/allow-volumed-ip": "osp-internalapi",
						"metallb.universe.tf/loadBalancerIPs":  "internal-lb-ip-1,internal-lb-ip-2",
					},
					"labels": {
						"internal": "true",
						"service":  "nova",
					},
				},
				"spec": map[string]any{
					"type": "LoadBalancer",
				},
			}

			rawSpec := map[string]any{
				"secret":           SecretName,
				"databaseInstance": "openstack",
				"messagingBus": map[string]any{
					"cluster": "rabbitmq",
				},
				"cinderAPI": map[string]any{
					"containerImage":     cinderv1.CinderAPIContainerImage,
					"networkAttachments": []string{"internalapi"},
					"override": map[string]any{
						"service": serviceOverride,
					},
				},
				"cinderScheduler": map[string]any{
					"containerImage":     cinderv1.CinderSchedulerContainerImage,
					"networkAttachments": []string{"internalapi"},
				},
				"cinderVolumes": map[string]any{
					"volume1": map[string]any{
						"containerImage":     cinderv1.CinderVolumeContainerImage,
						"networkAttachments": []string{"internalapi"},
					},
				},
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, rawSpec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			keystoneAPIName := keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPIName)
			keystoneAPI := keystone.GetKeystoneAPI(keystoneAPIName)
			keystoneAPI.Status.APIEndpoints["internal"] = "http://keystone-internal-openstack.testing"
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Status().Update(ctx, keystoneAPI.DeepCopy())).Should(Succeed())
			}, timeout, interval).Should(Succeed())
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			th.SimulateLoadBalancerServiceIP(cinderTest.CinderServiceInternal)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
		})
		It("Check the resulting endpoints of the generated sub-CRs", func() {
			th.SimulateStatefulSetReplicaReadyWithPods(
				cinderTest.CinderAPI,
				map[string][]string{cinderName.Namespace + "/internalapi": {"10.0.0.1"}},
			)
			th.SimulateStatefulSetReplicaReadyWithPods(
				cinderTest.CinderScheduler,
				map[string][]string{cinderName.Namespace + "/internalapi": {"10.0.0.1"}},
			)
			th.SimulateStatefulSetReplicaReadyWithPods(
				cinderTest.CinderVolumes[0],
				map[string][]string{cinderName.Namespace + "/internalapi": {"10.0.0.1"}},
			)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
			// Retrieve the generated resources
			cinder := GetCinder(cinderTest.Instance)
			api := GetCinderAPI(cinderTest.CinderAPI)
			sched := GetCinderScheduler(cinderTest.CinderScheduler)
			volume := GetCinderVolume(cinderTest.CinderVolumes[0])
			// Check CinderAPI NADs
			Expect(api.Spec.NetworkAttachments).To(Equal(cinder.Spec.CinderAPI.NetworkAttachments))
			// Check CinderScheduler NADs
			Expect(sched.Spec.NetworkAttachments).To(Equal(cinder.Spec.CinderScheduler.NetworkAttachments))
			// Check CinderVolume exists
			CinderVolumeExists(cinderTest.CinderVolumes[0])
			// Check CinderVolume NADs
			Expect(volume.Spec.NetworkAttachments).To(Equal(volume.Spec.NetworkAttachments))

			// As the internal endpoint has service override configured it
			// gets a LoadBalancer Service with MetalLB annotations
			service := th.GetService(cinderTest.CinderServiceInternal)
			Expect(service.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
			Expect(service.Name).To(Equal(cinderTest.CinderServiceInternal.Name))
			Expect(service.Spec.Ports).To(HaveLen(1))
			Expect(service.Spec.Ports[0].Name).To(Equal("internal"))
			Expect(service.Spec.Ports[0].Port).To(Equal(int32(8776)))
			Expect(service.Annotations).To(
				HaveKeyWithValue(commonservice.AnnotationHostnameKey, "cinder-internal."+cinder.Namespace+".svc"))
			Expect(service.Annotations).To(
				HaveKeyWithValue("metallb.universe.tf/address-pool", "osp-internalapi"))
			Expect(service.Annotations).To(
				HaveKeyWithValue("metallb.universe.tf/allow-volumed-ip", "osp-internalapi"))
			Expect(service.Annotations).To(
				HaveKeyWithValue("metallb.universe.tf/loadBalancerIPs", "internal-lb-ip-1,internal-lb-ip-2"))

			publicService := th.GetService(cinderTest.CinderServicePublic)
			Expect(publicService.Name).To(Equal(cinderTest.CinderServicePublic.Name))
			Expect(publicService.Spec.Ports).To(HaveLen(1))
			Expect(publicService.Spec.Ports[0].Name).To(Equal("public"))
			Expect(publicService.Spec.Ports[0].Port).To(Equal(int32(8776)))

			// check keystone endpoints
			keystoneEndpoint := keystone.GetKeystoneEndpoint(cinderTest.CinderKeystoneEndpoint)
			endpoints := keystoneEndpoint.Spec.Endpoints
			Expect(endpoints).To(HaveKeyWithValue("public", "http://cinder-public."+cinder.Namespace+".svc:8776/v3"))
			Expect(endpoints).To(HaveKeyWithValue("internal", "http://cinder-internal."+cinder.Namespace+".svc:8776/v3"))
		})

		It("uses endpointURL hosts for vhosts, keeps the in-cluster DNS hostname annotation for internal only", func() {
			th.SimulateStatefulSetReplicaReadyWithPods(
				cinderTest.CinderAPI,
				map[string][]string{cinderName.Namespace + "/internalapi": {"10.0.0.1"}},
			)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			instance := GetCinder(cinderTest.Instance)
			_, err := controllerutil.CreateOrPatch(ctx, k8sClient, instance, func() error {
				overrides := instance.Spec.CinderAPI.Override.Service
				overrides[commonservice.EndpointPublic] = commonservice.RoutedOverrideSpec{
					EndpointURL: ptr.To("http://cinder-public.example.org:8776/v3"),
					OverrideSpec: commonservice.OverrideSpec{
						Spec: &commonservice.OverrideServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
					},
				}
				internalOverride := overrides[commonservice.EndpointInternal]
				internalOverride.EndpointURL = ptr.To("http://cinder-internal.example.org:8776/v3")
				overrides[commonservice.EndpointInternal] = internalOverride
				instance.Spec.CinderAPI.Override.Service = overrides
				return nil
			})
			Expect(err).NotTo(HaveOccurred())

			endpoints := []struct {
				name string
				host string
				port string
			}{
				{name: cinderTest.CinderServicePublic.Name, host: "cinder-public.example.org", port: "public"},
				{name: cinderTest.CinderServiceInternal.Name, host: "cinder-internal.example.org", port: "internal"},
			}
			Eventually(func(g Gomega) {
				for _, endpoint := range endpoints {
					svc := &corev1.Service{}
					key := types.NamespacedName{Namespace: namespace, Name: endpoint.name}
					g.Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
					g.Expect(svc.Name).To(Equal(endpoint.name))
					g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
					g.Expect(svc.Spec.Ports).To(HaveLen(1))
					g.Expect(svc.Spec.Ports[0].Name).To(Equal(endpoint.port))
					g.Expect(svc.Spec.Ports[0].Port).To(Equal(int32(8776)))

					alias := endpoint.name + "." + namespace + ".svc"
					if endpoint.port == string(commonservice.EndpointPublic) {
						g.Expect(svc.Annotations).NotTo(HaveKey(commonservice.AnnotationHostnameKey))
					} else {
						g.Expect(svc.Annotations).To(HaveKeyWithValue(commonservice.AnnotationHostnameKey, alias))
					}
				}

				configSecret := &corev1.Secret{}
				g.Expect(k8sClient.Get(ctx, cinderTest.CinderConfigSecret, configSecret)).To(Succeed())
				config := string(configSecret.Data["10-cinder_wsgi.conf"])
				for _, endpoint := range endpoints {
					alias := endpoint.name + "." + namespace + ".svc"
					g.Expect(config).To(ContainSubstring(fmt.Sprintf(
						"ServerName %s\n  ServerAlias %s",
						endpoint.host,
						alias,
					)))
					g.Expect(config).To(ContainSubstring("ServerAlias " + alias + "." + clusterdns.GetDNSClusterDomain()))
					// preload the WSGI app in every worker at process start
					// so a request cannot race the app import
					g.Expect(config).To(ContainSubstring("process-group=" + endpoint.port + " application-group=%{GLOBAL}"))
				}
			}, timeout, interval).Should(Succeed())

			instance = GetCinder(cinderTest.Instance)
			_, err = controllerutil.CreateOrPatch(ctx, k8sClient, instance, func() error {
				overrides := instance.Spec.CinderAPI.Override.Service
				internalOverride := overrides[commonservice.EndpointInternal]
				internalOverride.EndpointURL = nil
				overrides[commonservice.EndpointInternal] = internalOverride
				publicOverride := overrides[commonservice.EndpointPublic]
				publicOverride.EndpointURL = ptr.To(fmt.Sprintf(
					"http://%s.%s.svc:8776/v3",
					cinderTest.CinderServicePublic.Name,
					namespace,
				))
				overrides[commonservice.EndpointPublic] = publicOverride
				instance.Spec.CinderAPI.Override.Service = overrides
				return nil
			})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				for _, endpoint := range endpoints {
					svc := &corev1.Service{}
					key := types.NamespacedName{Namespace: namespace, Name: endpoint.name}
					g.Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
					expectedHostname := endpoint.name + "." + namespace + ".svc"
					if endpoint.port == string(commonservice.EndpointPublic) {
						g.Expect(svc.Annotations).NotTo(HaveKey(commonservice.AnnotationHostnameKey))
					} else {
						g.Expect(svc.Annotations).To(HaveKeyWithValue(commonservice.AnnotationHostnameKey, expectedHostname))
					}
				}

				configSecret := &corev1.Secret{}
				g.Expect(k8sClient.Get(ctx, cinderTest.CinderConfigSecret, configSecret)).To(Succeed())
				config := string(configSecret.Data["10-cinder_wsgi.conf"])
				for _, endpoint := range endpoints {
					g.Expect(config).To(ContainSubstring("ServerName " + endpoint.name + "." + namespace + ".svc\n"))
					g.Expect(config).NotTo(ContainSubstring(endpoint.host))
				}
			}, timeout, interval).Should(Succeed())
		})

		It("keeps the default vhost ServerName when the public endpointURL is set without a LoadBalancer (Route)", func() {
			th.SimulateStatefulSetReplicaReadyWithPods(
				cinderTest.CinderAPI,
				map[string][]string{cinderName.Namespace + "/internalapi": {"10.0.0.1"}},
			)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			instance := GetCinder(cinderTest.Instance)
			_, err := controllerutil.CreateOrPatch(ctx, k8sClient, instance, func() error {
				instance.Spec.CinderAPI.Override.Service[commonservice.EndpointPublic] = commonservice.RoutedOverrideSpec{
					EndpointURL: ptr.To("http://cinder-route.example.org:8776/v3"),
				}
				return nil
			})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				configSecret := &corev1.Secret{}
				g.Expect(k8sClient.Get(ctx, cinderTest.CinderConfigSecret, configSecret)).To(Succeed())
				config := string(configSecret.Data["10-cinder_wsgi.conf"])
				// the router sends no SNI, so the route host must not be a ServerName
				g.Expect(config).NotTo(ContainSubstring("cinder-route.example.org"))
				g.Expect(config).To(ContainSubstring("ServerName " + cinderTest.CinderServicePublic.Name + "." + namespace + ".svc"))
			}, timeout, interval).Should(Succeed())
		})
	})
	When("Cinder endpoints are LoadBalancers that are then switched to ClusterIP", func() {
		BeforeEach(func() {
			rawSpec := GetDefaultCinderSpec()
			apiSpec := GetDefaultCinderAPISpec()
			apiSpec["override"] = map[string]any{
				"service": map[string]any{
					"internal": map[string]any{"spec": map[string]any{"type": "LoadBalancer"}},
					"public":   map[string]any{"spec": map[string]any{"type": "LoadBalancer"}},
				},
			}
			rawSpec["cinderAPI"] = apiSpec
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, rawSpec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 3306}}},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			keystoneAPIName := keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPIName)
			keystoneAPI := keystone.GetKeystoneAPI(keystoneAPIName)
			keystoneAPI.Status.APIEndpoints["internal"] = "http://keystone-internal-openstack.testing"
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Status().Update(ctx, keystoneAPI.DeepCopy())).Should(Succeed())
			}, timeout, interval).Should(Succeed())
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			// the controller creates Services one by one and stops at the first
			// LoadBalancer without an IP: give every LB an IP as it appears
			Eventually(func(g Gomega) {
				for _, name := range []types.NamespacedName{cinderTest.CinderServiceInternal, cinderTest.CinderServicePublic} {
					svc := th.GetService(name)
					if len(svc.Status.LoadBalancer.Ingress) == 0 {
						svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "10.0.0.5"}}
						g.Expect(k8sClient.Status().Update(ctx, svc)).To(Succeed())
					}
				}
			}, timeout, interval).Should(Succeed())
		})

		It("drops a stale dnsmasq hostname annotation when the public Service becomes ClusterIP", func() {
			name := cinderTest.CinderServicePublic
			Eventually(func(g Gomega) {
				instance := GetCinder(cinderTest.Instance)
				override := instance.Spec.CinderAPI.Override.Service[commonservice.EndpointPublic]
				override.Spec = nil
				instance.Spec.CinderAPI.Override.Service[commonservice.EndpointPublic] = override
				g.Expect(k8sClient.Update(ctx, instance)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(th.GetService(name).Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
			}, timeout, interval).Should(Succeed())

			// a registration left by a previous release, injected once the Service is ClusterIP
			Eventually(func(g Gomega) {
				svc := th.GetService(name)
				svc.Annotations[commonservice.AnnotationHostnameKey] = "cinder-public.stale.svc"
				g.Expect(k8sClient.Update(ctx, svc)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				svc := th.GetService(name)
				g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
				g.Expect(svc.Annotations).NotTo(HaveKey(commonservice.AnnotationHostnameKey))
			}, timeout, interval).Should(Succeed())
		})

		It("drops the dnsmasq hostname annotation", func() {
			name := cinderTest.CinderServiceInternal
			Eventually(func(g Gomega) {
				g.Expect(th.GetService(name).Annotations).To(HaveKey(commonservice.AnnotationHostnameKey))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				instance := GetCinder(cinderTest.Instance)
				override := instance.Spec.CinderAPI.Override.Service[commonservice.EndpointInternal]
				override.Spec = nil
				instance.Spec.CinderAPI.Override.Service[commonservice.EndpointInternal] = override
				g.Expect(k8sClient.Update(ctx, instance)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				svc := th.GetService(name)
				g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
				g.Expect(svc.Annotations).NotTo(HaveKey(commonservice.AnnotationHostnameKey))
			}, timeout, interval).Should(Succeed())
		})
	})
	When("A Cinder with TLS is created", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetTLSCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(th.DeleteInstance, CreateCinderAPI(cinderTest.Instance, GetDefaultCinderAPISpec()))
			DeferCleanup(th.DeleteInstance, CreateCinderScheduler(cinderTest.Instance, GetDefaultCinderSchedulerSpec()))
			DeferCleanup(th.DeleteInstance, CreateCinderVolume(cinderTest.Instance, GetDefaultCinderVolumeSpec()))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderName).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBTLSDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
		})

		It("reports that the CA secret is missing", func() {
			th.ExpectCondition(
				cinderTest.CinderAPI,
				ConditionGetterFunc(CinderAPIConditionGetter),
				condition.TLSInputReadyCondition,
				corev1.ConditionFalse,
			)

			th.ExpectCondition(
				cinderTest.CinderScheduler,
				ConditionGetterFunc(CinderSchedulerConditionGetter),
				condition.TLSInputReadyCondition,
				corev1.ConditionFalse,
			)
		})

		It("reports that the internal cert secret is missing", func() {
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCABundleSecret(cinderTest.CABundleSecret))
			th.ExpectCondition(
				cinderTest.CinderAPI,
				ConditionGetterFunc(CinderAPIConditionGetter),
				condition.TLSInputReadyCondition,
				corev1.ConditionFalse,
			)
		})

		It("reports that the public cert secret is missing", func() {
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCABundleSecret(cinderTest.CABundleSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.InternalCertSecret))
			th.ExpectCondition(
				cinderTest.CinderAPI,
				ConditionGetterFunc(CinderAPIConditionGetter),
				condition.TLSInputReadyCondition,
				corev1.ConditionFalse,
			)
		})

		It("should create config-data and scripts ConfigMaps", func() {
			keystoneAPI := keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPI)
			cf := th.GetSecret(cinderTest.CinderConfigSecret)
			Expect(cf).ShouldNot(BeNil())
			conf := cf.Data[cinder.MyCnfFileName]
			Expect(conf).To(
				ContainSubstring("[client]\nssl-ca=/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem\nssl=1"))
			Eventually(func() corev1.Secret {
				return th.GetSecret(cinderTest.CinderConfigScripts)
			}, timeout, interval).ShouldNot(BeNil())
		})

		It("Creates CinderAPI", func() {
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCABundleSecret(cinderTest.CABundleSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.InternalCertSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.PublicCertSecret))
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			CinderAPIExists(cinderTest.Instance)

			th.ExpectCondition(
				cinderTest.CinderAPI,
				ConditionGetterFunc(CinderAPIConditionGetter),
				condition.TLSInputReadyCondition,
				corev1.ConditionTrue,
			)

			d := th.GetStatefulSet(cinderTest.CinderAPI)
			// Check the resulting deployment fields
			Expect(int(*d.Spec.Replicas)).To(Equal(1))
			Expect(d.Spec.Template.Spec.Volumes).To(HaveLen(10))
			Expect(d.Spec.Template.Spec.Containers).To(HaveLen(2))

			// cert deployment volumes
			th.AssertVolumeExists(cinderTest.CABundleSecret.Name, d.Spec.Template.Spec.Volumes)
			th.AssertVolumeExists(cinderTest.InternalCertSecret.Name, d.Spec.Template.Spec.Volumes)
			th.AssertVolumeExists(cinderTest.PublicCertSecret.Name, d.Spec.Template.Spec.Volumes)

			// cert volumeMounts
			container := d.Spec.Template.Spec.Containers[1]
			th.AssertVolumeMountPathExists(cinderTest.InternalCertSecret.Name, "", "tls.key", container.VolumeMounts)
			th.AssertVolumeMountPathExists(cinderTest.InternalCertSecret.Name, "", "tls.crt", container.VolumeMounts)
			th.AssertVolumeMountPathExists(cinderTest.PublicCertSecret.Name, "", "tls.key", container.VolumeMounts)
			th.AssertVolumeMountPathExists(cinderTest.PublicCertSecret.Name, "", "tls.crt", container.VolumeMounts)
			th.AssertVolumeMountPathExists(cinderTest.CABundleSecret.Name, "", "tls-ca-bundle.pem", container.VolumeMounts)

			Expect(container.ReadinessProbe.HTTPGet.Scheme).To(Equal(corev1.URISchemeHTTPS))
			Expect(container.LivenessProbe.HTTPGet.Scheme).To(Equal(corev1.URISchemeHTTPS))
		})
		It("Creates CinderScheduler", func() {
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCABundleSecret(cinderTest.CABundleSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.InternalCertSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.PublicCertSecret))
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			CinderSchedulerExists(cinderTest.Instance)

			th.ExpectCondition(
				cinderTest.CinderScheduler,
				ConditionGetterFunc(CinderSchedulerConditionGetter),
				condition.TLSInputReadyCondition,
				corev1.ConditionTrue,
			)

			ss := th.GetStatefulSet(cinderTest.CinderScheduler)
			// Check the resulting deployment fields
			Expect(int(*ss.Spec.Replicas)).To(Equal(1))
			Expect(ss.Spec.Template.Spec.Volumes).To(HaveLen(6))
			Expect(ss.Spec.Template.Spec.Containers).To(HaveLen(2))

			// cert deployment volumes
			th.AssertVolumeExists(cinderTest.CABundleSecret.Name, ss.Spec.Template.Spec.Volumes)

			// cert volumeMounts
			container := ss.Spec.Template.Spec.Containers[1]
			th.AssertVolumeMountPathExists(cinderTest.CABundleSecret.Name, "", "tls-ca-bundle.pem", container.VolumeMounts)
		})
		It("Creates CinderVolume", func() {
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCABundleSecret(cinderTest.CABundleSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.InternalCertSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.PublicCertSecret))
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			CinderVolumeExists(cinderTest.Instance)
			// follow up to check CA cert moun on c-v when fully integrated in functional tests
		})
		It("Assert Services are created", func() {
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCABundleSecret(cinderTest.CABundleSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.InternalCertSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.PublicCertSecret))
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			th.AssertServiceExists(cinderTest.CinderServicePublic)
			th.AssertServiceExists(cinderTest.CinderServiceInternal)

			// check keystone endpoints
			keystoneEndpoint := keystone.GetKeystoneEndpoint(cinderTest.CinderKeystoneEndpoint)
			endpoints := keystoneEndpoint.Spec.Endpoints
			Expect(endpoints).To(HaveKeyWithValue("public", "https://cinder-public."+namespace+".svc:8776/v3"))
			Expect(endpoints).To(HaveKeyWithValue("internal", "https://cinder-internal."+namespace+".svc:8776/v3"))

			keystoneService := keystone.GetKeystoneService(cinderTest.CinderBlockStorageService)
			Expect(keystoneService.Spec.ServiceType).To(Equal(cinder.ServiceTypeBlockStorage))
			Expect(keystoneService.Spec.ServiceName).To(Equal(cinder.ServiceNameBlockStorage))

			keystoneEndpoint = keystone.GetKeystoneEndpoint(cinderTest.CinderBlockStorageEndpoint)
			endpoints = keystoneEndpoint.Spec.Endpoints
			Expect(endpoints).To(HaveKeyWithValue("public", "https://cinder-public."+namespace+".svc:8776/v3"))
			Expect(endpoints).To(HaveKeyWithValue("internal", "https://cinder-internal."+namespace+".svc:8776/v3"))
		})

		It("reconfigures the cinder pods when CA changes", func() {
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCABundleSecret(cinderTest.CABundleSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.InternalCertSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.PublicCertSecret))
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			CinderAPIExists(cinderTest.Instance)
			CinderSchedulerExists(cinderTest.Instance)
			CinderVolumeExists(cinderTest.Instance)

			// Grab the current config hash
			apiOriginalHash := GetEnvVarValue(
				th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.Containers[0].Env, "CONFIG_HASH", "")
			Expect(apiOriginalHash).NotTo(BeEmpty())
			schedulerOriginalHash := GetEnvVarValue(
				th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.Containers[0].Env, "CONFIG_HASH", "")
			Expect(schedulerOriginalHash).NotTo(BeEmpty())

			// Change the content of the CA secret
			th.UpdateSecret(cinderTest.CABundleSecret, "tls-ca-bundle.pem", []byte("DifferentCAData"))

			// Assert that the deployment is updated
			Eventually(func(g Gomega) {
				newHash := GetEnvVarValue(
					th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.Containers[0].Env, "CONFIG_HASH", "")
				g.Expect(newHash).NotTo(BeEmpty())
				g.Expect(newHash).NotTo(Equal(apiOriginalHash))
			}, timeout, interval).Should(Succeed())
			Eventually(func(g Gomega) {
				newHash := GetEnvVarValue(
					th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.Containers[0].Env, "CONFIG_HASH", "")
				g.Expect(newHash).NotTo(BeEmpty())
				g.Expect(newHash).NotTo(Equal(schedulerOriginalHash))
			}, timeout, interval).Should(Succeed())
		})
	})
	When("Cinder is created with topologyRef", func() {
		var topologyRef, topologyRefAlt *topologyv1.TopoRef
		BeforeEach(func() {
			// Create Test Topologies
			for _, t := range cinderTest.CinderTopologies {
				// Build the topology Spec
				topologySpec, _ := GetSampleTopologySpec(t.Name)
				infra.CreateTopology(t, topologySpec)
			}
			spec := GetDefaultCinderSpec()

			topologyRef = &topologyv1.TopoRef{
				Name:      cinderTest.CinderTopologies[0].Name,
				Namespace: cinderTest.CinderTopologies[0].Namespace,
			}
			topologyRefAlt = &topologyv1.TopoRef{
				Name:      cinderTest.CinderTopologies[1].Name,
				Namespace: cinderTest.CinderTopologies[1].Namespace,
			}
			spec["topologyRef"] = map[string]any{
				"name": topologyRef.Name,
			}
			// Override topologyRef for cinderVolume subCR
			spec["cinderVolumes"] = map[string]any{
				"volume1": map[string]any{},
			}

			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderName).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
		})
		It("sets topology in CR status", func() {
			expectedTopology := &topologyv1.TopoRef{
				Name:      topologyRef.Name,
				Namespace: topologyRef.Namespace,
			}
			var finalizers []string
			Eventually(func(g Gomega) {
				tp := infra.GetTopology(types.NamespacedName{
					Name:      expectedTopology.Name,
					Namespace: expectedTopology.Namespace,
				})
				g.Expect(tp.GetFinalizers()).To(HaveLen(3))
				finalizers = tp.GetFinalizers()

				cinderAPI := GetCinderAPI(cinderTest.CinderAPI)
				g.Expect(cinderAPI.Status.LastAppliedTopology).ToNot(BeNil())
				g.Expect(cinderAPI.Status.LastAppliedTopology).To(Equal(expectedTopology))
				g.Expect(finalizers).To(ContainElement(
					fmt.Sprintf("openstack.org/cinderapi-%s", cinderAPI.Name)))

				cinderScheduler := GetCinderScheduler(cinderTest.CinderScheduler)
				g.Expect(cinderScheduler.Status.LastAppliedTopology).ToNot(BeNil())
				g.Expect(cinderScheduler.Status.LastAppliedTopology).To(Equal(expectedTopology))
				g.Expect(finalizers).To(ContainElement(
					fmt.Sprintf("openstack.org/cinderscheduler-%s", cinderScheduler.Name)))

				cinderVolume := GetCinderVolume(cinderTest.CinderVolumes[0])
				g.Expect(cinderVolume.Status.LastAppliedTopology).ToNot(BeNil())
				g.Expect(cinderVolume.Status.LastAppliedTopology).To(Equal(expectedTopology))
				g.Expect(finalizers).To(ContainElement(
					fmt.Sprintf("openstack.org/cindervolume-%s", cinderVolume.Name)))
			}, timeout, interval).Should(Succeed())
		})
		It("sets Topology in resource specs", func() {
			Eventually(func(g Gomega) {
				_, expectedTopologySpecObj := GetSampleTopologySpec(topologyRef.Name)
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.Affinity).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.TopologySpreadConstraints).ToNot(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.TopologySpreadConstraints).To(Equal(expectedTopologySpecObj))
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.Affinity).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.TopologySpreadConstraints).ToNot(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.TopologySpreadConstraints).To(Equal(expectedTopologySpecObj))
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.Affinity).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.TopologySpreadConstraints).ToNot(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.TopologySpreadConstraints).To(Equal(expectedTopologySpecObj))
			}, timeout, interval).Should(Succeed())
		})
		It("updates topology when the reference changes", func() {
			expectedTopology := &topologyv1.TopoRef{
				Name:      topologyRefAlt.Name,
				Namespace: topologyRefAlt.Namespace,
			}
			var finalizers []string
			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderTest.Instance)
				cinder.Spec.TopologyRef.Name = expectedTopology.Name
				g.Expect(k8sClient.Update(ctx, cinder)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				tp := infra.GetTopology(types.NamespacedName{
					Name:      expectedTopology.Name,
					Namespace: expectedTopology.Namespace,
				})
				finalizers = tp.GetFinalizers()
				g.Expect(finalizers).To(HaveLen(3))

				cinderAPI := GetCinderAPI(cinderTest.CinderAPI)
				g.Expect(cinderAPI.Status.LastAppliedTopology).ToNot(BeNil())
				g.Expect(cinderAPI.Status.LastAppliedTopology).To(Equal(expectedTopology))
				g.Expect(finalizers).To(ContainElement(
					fmt.Sprintf("openstack.org/cinderapi-%s", cinderAPI.Name)))

				cinderScheduler := GetCinderScheduler(cinderTest.CinderScheduler)
				g.Expect(cinderScheduler.Status.LastAppliedTopology).ToNot(BeNil())
				g.Expect(cinderScheduler.Status.LastAppliedTopology).To(Equal(expectedTopology))
				g.Expect(finalizers).To(ContainElement(
					fmt.Sprintf("openstack.org/cinderscheduler-%s", cinderScheduler.Name)))

				cinderVolume := GetCinderVolume(cinderTest.CinderVolumes[0])
				g.Expect(cinderVolume.Status.LastAppliedTopology).ToNot(BeNil())
				g.Expect(cinderVolume.Status.LastAppliedTopology).To(Equal(expectedTopology))
				g.Expect(finalizers).To(ContainElement(
					fmt.Sprintf("openstack.org/cindervolume-%s", cinderVolume.Name)))

				// Get the previous topology and verify there are no finalizers
				// anymore
				tp = infra.GetTopology(types.NamespacedName{
					Name:      cinderTest.CinderTopologies[0].Name,
					Namespace: cinderTest.CinderTopologies[0].Namespace,
				})
				g.Expect(tp.GetFinalizers()).To(BeEmpty())
			}, timeout, interval).Should(Succeed())
		})
		It("overrides topology when the reference changes", func() {
			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderTest.Instance)
				//Patch CinderAPI Spec
				newAPI := GetCinderAPISpec(cinderTest.CinderAPI)
				newAPI.TopologyRef.Name = cinderTest.CinderTopologies[1].Name
				cinder.Spec.CinderAPI = newAPI
				//Patch CinderScheduler Spec
				newSch := GetCinderSchedulerSpec(cinderTest.CinderScheduler)
				newSch.TopologyRef.Name = cinderTest.CinderTopologies[2].Name
				cinder.Spec.CinderScheduler = newSch
				// Patch CinderVolume (volume1) Spec
				newVol := GetCinderVolumeSpec(cinderTest.CinderVolumes[0])
				newVol.TopologyRef.Name = cinderTest.CinderTopologies[3].Name
				cinder.Spec.CinderVolumes["volume1"] = newVol
				g.Expect(k8sClient.Update(ctx, cinder)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				expectedTopology := &topologyv1.TopoRef{
					Name:      cinderTest.CinderTopologies[1].Name,
					Namespace: cinderTest.CinderTopologies[1].Namespace,
				}
				tp := infra.GetTopology(types.NamespacedName{
					Name:      expectedTopology.Name,
					Namespace: expectedTopology.Namespace,
				})
				finalizers := tp.GetFinalizers()
				g.Expect(finalizers).To(HaveLen(1))

				cinderAPI := GetCinderAPI(cinderTest.CinderAPI)
				g.Expect(cinderAPI.Status.LastAppliedTopology).ToNot(BeNil())
				g.Expect(cinderAPI.Status.LastAppliedTopology).To(Equal(expectedTopology))
				g.Expect(finalizers).To(ContainElement(
					fmt.Sprintf("openstack.org/cinderapi-%s", cinderAPI.Name)))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				expectedTopology := &topologyv1.TopoRef{
					Name:      cinderTest.CinderTopologies[2].Name,
					Namespace: cinderTest.CinderTopologies[2].Namespace,
				}
				tp := infra.GetTopology(types.NamespacedName{
					Name:      expectedTopology.Name,
					Namespace: expectedTopology.Namespace,
				})
				finalizers := tp.GetFinalizers()
				g.Expect(finalizers).To(HaveLen(1))

				cinderScheduler := GetCinderScheduler(cinderTest.CinderScheduler)
				g.Expect(cinderScheduler.Status.LastAppliedTopology).ToNot(BeNil())
				g.Expect(cinderScheduler.Status.LastAppliedTopology).To(Equal(expectedTopology))
				g.Expect(finalizers).To(ContainElement(
					fmt.Sprintf("openstack.org/cinderscheduler-%s", cinderScheduler.Name)))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				expectedTopology := &topologyv1.TopoRef{
					Name:      cinderTest.CinderTopologies[3].Name,
					Namespace: cinderTest.CinderTopologies[3].Namespace,
				}
				tp := infra.GetTopology(types.NamespacedName{
					Name:      expectedTopology.Name,
					Namespace: expectedTopology.Namespace,
				})
				finalizers := tp.GetFinalizers()
				g.Expect(finalizers).To(HaveLen(1))

				cinderVolume := GetCinderVolume(cinderTest.CinderVolumes[0])
				g.Expect(cinderVolume.Status.LastAppliedTopology).ToNot(BeNil())
				g.Expect(cinderVolume.Status.LastAppliedTopology).To(Equal(expectedTopology))
				g.Expect(finalizers).To(ContainElement(
					fmt.Sprintf("openstack.org/cindervolume-%s", cinderVolume.Name)))
			}, timeout, interval).Should(Succeed())
		})
		It("removes topologyRef from the spec", func() {
			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderTest.Instance)
				// Remove the TopologyRef from the existing Cinder .Spec
				cinder.Spec.TopologyRef = nil
				g.Expect(k8sClient.Update(ctx, cinder)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				cinderAPI := GetCinderAPI(cinderTest.CinderAPI)
				g.Expect(cinderAPI.Status.LastAppliedTopology).Should(BeNil())
				cinderScheduler := GetCinderScheduler(cinderTest.CinderScheduler)
				g.Expect(cinderScheduler.Status.LastAppliedTopology).Should(BeNil())
				cinderVolume := GetCinderVolume(cinderTest.CinderVolumes[0])
				g.Expect(cinderVolume.Status.LastAppliedTopology).Should(BeNil())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.TopologySpreadConstraints).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.Affinity).ToNot(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.TopologySpreadConstraints).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.Affinity).ToNot(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.TopologySpreadConstraints).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.Affinity).ToNot(BeNil())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				for _, topology := range cinderTest.CinderTopologies {
					// Get the current topology and verify there are no finalizers
					tp := infra.GetTopology(types.NamespacedName{
						Name:      topology.Name,
						Namespace: topology.Namespace,
					})
					g.Expect(tp.GetFinalizers()).To(BeEmpty())
				}
			}, timeout, interval).Should(Succeed())
		})
	})

	When("A Cinder is created with nodeSelector", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["nodeSelector"] = map[string]any{
				"foo": "bar",
			}
			spec["cinderVolumes"] = map[string]any{
				"volume1": map[string]any{
					"containerImage": cinderv1.CinderVolumeContainerImage,
				},
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderName).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
		})

		It("sets nodeSelector in resource specs", func() {
			Eventually(func(g Gomega) {
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
			}, timeout, interval).Should(Succeed())
		})

		It("updates nodeSelector in resource specs when changed", func() {
			Eventually(func(g Gomega) {
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderName)
				newNodeSelector := map[string]string{
					"foo2": "bar2",
				}
				cinder.Spec.NodeSelector = &newNodeSelector
				g.Expect(k8sClient.Update(ctx, cinder)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				th.SimulateJobSuccess(cinderTest.CinderDBSync)
				th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo2": "bar2"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo2": "bar2"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo2": "bar2"}))
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo2": "bar2"}))
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo2": "bar2"}))
			}, timeout, interval).Should(Succeed())
		})

		It("removes nodeSelector from resource specs when cleared", func() {
			Eventually(func(g Gomega) {
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderName)
				emptyNodeSelector := map[string]string{}
				cinder.Spec.NodeSelector = &emptyNodeSelector
				g.Expect(k8sClient.Update(ctx, cinder)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				th.SimulateJobSuccess(cinderTest.CinderDBSync)
				th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(BeNil())
			}, timeout, interval).Should(Succeed())
		})

		It("removes nodeSelector from resource specs when nilled", func() {
			Eventually(func(g Gomega) {
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderName)
				cinder.Spec.NodeSelector = nil
				g.Expect(k8sClient.Update(ctx, cinder)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				th.SimulateJobSuccess(cinderTest.CinderDBSync)
				th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(BeNil())
			}, timeout, interval).Should(Succeed())
		})

		It("allows nodeSelector service override", func() {
			Eventually(func(g Gomega) {
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderName)
				apiNodeSelector := map[string]string{
					"foo": "api",
				}
				cinder.Spec.CinderAPI.NodeSelector = &apiNodeSelector
				schedulerNodeSelector := map[string]string{
					"foo": "scheduler",
				}
				cinder.Spec.CinderScheduler.NodeSelector = &schedulerNodeSelector
				volumeNodeSelector := map[string]string{
					"foo": "volume",
				}
				volume := cinder.Spec.CinderVolumes["volume1"]
				volume.NodeSelector = &volumeNodeSelector
				cinder.Spec.CinderVolumes["volume1"] = volume
				g.Expect(k8sClient.Update(ctx, cinder)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				th.SimulateJobSuccess(cinderTest.CinderDBSync)
				th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "api"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "scheduler"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "volume"}))
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
			}, timeout, interval).Should(Succeed())
		})

		It("allows nodeSelector service override to empty", func() {
			Eventually(func(g Gomega) {
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderName)
				apiNodeSelector := map[string]string{}
				cinder.Spec.CinderAPI.NodeSelector = &apiNodeSelector
				schedulerNodeSelector := map[string]string{}
				cinder.Spec.CinderScheduler.NodeSelector = &schedulerNodeSelector
				volumeNodeSelector := map[string]string{}
				volume := cinder.Spec.CinderVolumes["volume1"]
				volume.NodeSelector = &volumeNodeSelector
				cinder.Spec.CinderVolumes["volume1"] = volume
				g.Expect(k8sClient.Update(ctx, cinder)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				th.SimulateJobSuccess(cinderTest.CinderDBSync)
				th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
				g.Expect(th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.NodeSelector).To(BeNil())
				g.Expect(th.GetJob(cinderTest.CinderDBSync).Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
				g.Expect(GetCronJob(cinderTest.CinderDBPurge).Spec.JobTemplate.Spec.Template.Spec.NodeSelector).To(Equal(map[string]string{"foo": "bar"}))
			}, timeout, interval).Should(Succeed())
		})

	})

	When("A Cinder is created with a custom DBPurge configuration", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["dbPurge"] = map[string]any{
				"schedule": "0 3 * * *",
				"age":      10,
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderName).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})

		It("creates the db-purge CronJob with the configured schedule and age", func() {
			Eventually(func(g Gomega) {
				cronJob := GetCronJob(cinderTest.CinderDBPurge)
				g.Expect(cronJob.Spec.Schedule).To(Equal("0 3 * * *"))
				g.Expect(cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args).To(
					ContainElement(ContainSubstring("db purge 10")))
			}, timeout, interval).Should(Succeed())
		})

		It("updates the db-purge CronJob when schedule and age change", func() {
			Eventually(func(g Gomega) {
				cronJob := GetCronJob(cinderTest.CinderDBPurge)
				g.Expect(cronJob.Spec.Schedule).To(Equal("0 3 * * *"))
				g.Expect(cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args).To(
					ContainElement(ContainSubstring("db purge 10")))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderName)
				cinder.Spec.DBPurge.Schedule = "30 5 * * *"
				cinder.Spec.DBPurge.Age = 20
				g.Expect(k8sClient.Update(ctx, cinder)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				cronJob := GetCronJob(cinderTest.CinderDBPurge)
				g.Expect(cronJob.Spec.Schedule).To(Equal("30 5 * * *"))
				g.Expect(cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args).To(
					ContainElement(ContainSubstring("db purge 20")))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder CR instance is built with ExtraMounts", func() {
		BeforeEach(func() {
			rawSpec := map[string]any{
				"secret":           SecretName,
				"databaseInstance": "openstack",
				"messagingBus": map[string]any{
					"cluster": "rabbitmq",
				},
				"extraMounts": GetExtraMounts(),
				"cinderAPI": map[string]any{
					"containerImage": cinderv1.CinderAPIContainerImage,
				},
				"cinderScheduler": map[string]any{
					"containerImage": cinderv1.CinderSchedulerContainerImage,
				},
				"cinderVolumes": map[string]any{
					"volume1": map[string]any{
						"containerImage": cinderv1.CinderVolumeContainerImage,
					},
				},
			}

			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, rawSpec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			keystoneAPIName := keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPIName)
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})

		It("Check the extraMounts of the resulting StatefulSets", func() {
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
			// Retrieve the generated resources
			volume := cinderTest.CinderVolumes[0]
			th.SimulateStatefulSetReplicaReady(volume)
			ss := th.GetStatefulSet(volume)
			// Check the resulting deployment replicas
			Expect(int(*ss.Spec.Replicas)).To(Equal(1))
			// Assert Volume exists in the StatefulSet
			th.AssertVolumeExists(CinderCephExtraMountsSecretName, ss.Spec.Template.Spec.Volumes)
			// Get the cinder-volume container
			Expect(ss.Spec.Template.Spec.Containers).To(HaveLen(2))
			container := ss.Spec.Template.Spec.Containers[1]
			// Inspect VolumeMounts and make sure we have the Ceph MountPath
			// provided through extraMounts
			th.AssertVolumeMountPathExists(CinderCephExtraMountsSecretName,
				CinderCephExtraMountsPath, "", container.VolumeMounts)
		})
	})

	When("Cinder instance has notifications enabled", func() {
		BeforeEach(func() {
			rawSpec := map[string]any{
				"secret":           SecretName,
				"databaseInstance": "openstack",
				"messagingBus": map[string]any{
					"cluster": "rabbitmq",
				},
				"notificationsBus": map[string]any{
					"cluster": "rabbitmq",
				},
				"cinderAPI": map[string]any{
					"containerImage": cinderv1.CinderAPIContainerImage,
				},
				"cinderScheduler": map[string]any{
					"containerImage": cinderv1.CinderSchedulerContainerImage,
				},
				"cinderVolumes": map[string]any{
					"volume1": map[string]any{
						"containerImage": cinderv1.CinderVolumeContainerImage,
					},
				},
			}

			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, rawSpec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			// Simulate the notifications TransportURL being ready (separate from messaging)
			notificationsTransportURLName := types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      fmt.Sprintf("%s-cinder-notifications-transport", cinderTest.Instance.Name),
			}
			infra.SimulateTransportURLReady(notificationsTransportURLName)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			keystoneAPIName := keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystoneAPIName)
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})
		It("Checks the status contains the notifications TransportURL entry", func() {
			th.ExpectCondition(
				cinderTest.Instance,
				ConditionGetterFunc(CinderConditionGetter),
				condition.NotificationBusInstanceReadyCondition,
				corev1.ConditionTrue,
			)

			// Verify that separate TransportURL CRs exist even with same cluster
			Eventually(func(g Gomega) {
				mainTransportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(mainTransportURL).ToNot(BeNil())

				notificationsTransportURLName := types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      fmt.Sprintf("%s-cinder-notifications-transport", cinderTest.Instance.Name),
				}
				notificationsTransportURL := infra.GetTransportURL(notificationsTransportURLName)
				g.Expect(notificationsTransportURL).ToNot(BeNil())

				// Verify they are different TransportURL CRs
				g.Expect(mainTransportURL.Name).ToNot(Equal(notificationsTransportURL.Name))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderTest.Instance)
				g.Expect(cinder.Status.TransportURLSecret).ToNot(Equal(""))
				g.Expect(cinder.Status.NotificationsURLSecret).ToNot(BeNil())
			}, timeout, interval).Should(Succeed())
		})
	})
	// Run MariaDBAccount suite tests.  these are pre-packaged ginkgo tests
	// that exercise standard account create / update patterns that should be
	// common to all controllers that ensure MariaDBAccount CRs.
	mariadbSuite := &mariadb_test.MariaDBTestHarness{
		PopulateHarness: func(harness *mariadb_test.MariaDBTestHarness) {
			harness.Setup(
				"Cinder",
				cinderTest.Instance.Namespace,
				cinder.DatabaseName,
				"openstack.org/cinder",
				mariadb,
				timeout,
				interval,
			)
		},
		// Generate a fully running Cinder service given an accountName
		// needs to make it all the way to the end where the mariadb finalizers
		// are removed from unused accounts since that's part of what we are testing
		SetupCR: func(accountName types.NamespacedName) {
			spec := GetTLSCinderSpec()
			spec["databaseAccount"] = accountName.Name

			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(th.DeleteInstance, CreateCinderAPI(cinderTest.Instance, GetDefaultCinderAPISpec()))
			DeferCleanup(th.DeleteInstance, CreateCinderScheduler(cinderTest.Instance, GetDefaultCinderSchedulerSpec()))
			DeferCleanup(th.DeleteInstance, CreateCinderVolume(cinderTest.Instance, GetDefaultCinderVolumeSpec()))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderName).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(accountName)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)

			DeferCleanup(k8sClient.Delete, ctx, th.CreateCABundleSecret(cinderTest.CABundleSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.InternalCertSecret))
			DeferCleanup(k8sClient.Delete, ctx, th.CreateCertSecret(cinderTest.PublicCertSecret))
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			th.AssertServiceExists(cinderTest.CinderServicePublic)
			th.AssertServiceExists(cinderTest.CinderServiceInternal)

			// check keystone endpoints
			keystoneEndpoint := keystone.GetKeystoneEndpoint(cinderTest.CinderKeystoneEndpoint)
			endpoints := keystoneEndpoint.Spec.Endpoints
			Expect(endpoints).To(HaveKeyWithValue("public", "https://cinder-public."+namespace+".svc:8776/v3"))
			Expect(endpoints).To(HaveKeyWithValue("internal", "https://cinder-internal."+namespace+".svc:8776/v3"))

			keystoneService := keystone.GetKeystoneService(cinderTest.CinderBlockStorageService)
			Expect(keystoneService.Spec.ServiceType).To(Equal(cinder.ServiceTypeBlockStorage))
			Expect(keystoneService.Spec.ServiceName).To(Equal(cinder.ServiceNameBlockStorage))

			keystoneEndpoint = keystone.GetKeystoneEndpoint(cinderTest.CinderBlockStorageEndpoint)
			endpoints = keystoneEndpoint.Spec.Endpoints
			Expect(endpoints).To(HaveKeyWithValue("public", "https://cinder-public."+namespace+".svc:8776/v3"))
			Expect(endpoints).To(HaveKeyWithValue("internal", "https://cinder-internal."+namespace+".svc:8776/v3"))

		},
		// Change the account name in the service to a new name
		UpdateAccount: func(newAccountName types.NamespacedName) {

			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderName)
				cinder.Spec.DatabaseAccount = newAccountName.Name
				g.Expect(th.K8sClient.Update(ctx, cinder)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

		},
		// delete the instance to exercise finalizer removal
		DeleteCR: func() {
			th.DeleteInstance(GetCinder(cinderName))
		},
	}

	mariadbSuite.RunBasicSuite()

})

var _ = Describe("Cinder with RabbitMQ Quorum Queues", func() {
	var memcachedSpec memcachedv1.MemcachedSpec

	BeforeEach(func() {
		err := os.Setenv("OPERATOR_TEMPLATES", "../../templates")
		Expect(err).NotTo(HaveOccurred())

		memcachedSpec = memcachedv1.MemcachedSpec{
			MemcachedSpecCore: memcachedv1.MemcachedSpecCore{
				Replicas: ptr.To(int32(3)),
			},
		}
	})

	When("Cinder is created with quorum queues enabled", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, infra.CreateTransportURLSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName, true))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should generate config with quorum queue settings when enabled", func() {
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			Eventually(func(g Gomega) {
				configSecret := th.GetSecret(cinderTest.CinderConfigSecret)
				g.Expect(configSecret).ShouldNot(BeNil())

				conf := configSecret.Data["00-global-defaults.conf"]
				configString := string(conf)
				g.Expect(configString).Should(ContainSubstring("[oslo_messaging_rabbit]"))
				g.Expect(configString).Should(ContainSubstring("rabbit_quorum_queue=true"))
				g.Expect(configString).Should(ContainSubstring("rabbit_transient_quorum_queue=true"))
				g.Expect(configString).Should(ContainSubstring("amqp_durable_queues=true"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder quorum queues are toggled from disabled to enabled", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, infra.CreateTransportURLSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName, false))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should update config when quorum queues are enabled after being disabled", func() {
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			// Verify config without quorum queue settings when disabled
			Eventually(func(g Gomega) {
				configSecret := th.GetSecret(cinderTest.CinderConfigSecret)
				g.Expect(configSecret).ShouldNot(BeNil())

				conf := configSecret.Data["00-global-defaults.conf"]
				configString := string(conf)
				g.Expect(configString).Should(ContainSubstring("[oslo_messaging_rabbit]"))
				g.Expect(configString).ShouldNot(ContainSubstring("rabbit_quorum_queue=true"))
				g.Expect(configString).ShouldNot(ContainSubstring("rabbit_transient_quorum_queue=true"))
				g.Expect(configString).ShouldNot(ContainSubstring("amqp_durable_queues=true"))
			}, timeout, interval).Should(Succeed())

			// Enable quorum queues by updating the secret
			secret := th.GetSecret(types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      cinderTest.RabbitmqSecretName,
			})
			secret.Data["quorumqueues"] = []byte("true")
			Expect(k8sClient.Update(ctx, &secret)).Should(Succeed())

			// Verify config with quorum queue settings when enabled
			Eventually(func(g Gomega) {
				configSecret := th.GetSecret(cinderTest.CinderConfigSecret)
				g.Expect(configSecret).ShouldNot(BeNil())

				conf := configSecret.Data["00-global-defaults.conf"]
				configString := string(conf)
				g.Expect(configString).Should(ContainSubstring("[oslo_messaging_rabbit]"))
				g.Expect(configString).Should(ContainSubstring("rabbit_quorum_queue=true"))
				g.Expect(configString).Should(ContainSubstring("rabbit_transient_quorum_queue=true"))
				g.Expect(configString).Should(ContainSubstring("amqp_durable_queues=true"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder is created without quorum queue setting in secret", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should generate config without quorum queue settings when not specified", func() {
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			Eventually(func(g Gomega) {
				configSecret := th.GetSecret(cinderTest.CinderConfigSecret)
				g.Expect(configSecret).ShouldNot(BeNil())

				conf := configSecret.Data["00-global-defaults.conf"]
				configString := string(conf)
				g.Expect(configString).Should(ContainSubstring("[oslo_messaging_rabbit]"))
				g.Expect(configString).ShouldNot(ContainSubstring("rabbit_quorum_queue=true"))
				g.Expect(configString).ShouldNot(ContainSubstring("rabbit_transient_quorum_queue=true"))
				g.Expect(configString).ShouldNot(ContainSubstring("amqp_durable_queues=true"))
			}, timeout, interval).Should(Succeed())
		})
	})
})

var _ = Describe("Cinder Webhook", func() {

	BeforeEach(func() {
		err := os.Setenv("OPERATOR_TEMPLATES", "../../templates")
		Expect(err).NotTo(HaveOccurred())
	})

	It("rejects with wrong CinderAPI service override endpoint type", func() {
		spec := GetDefaultCinderSpec()
		apiSpec := GetDefaultCinderAPISpec()
		apiSpec["override"] = map[string]any{
			"service": map[string]any{
				"internal": map[string]any{},
				"wrooong":  map[string]any{},
			},
		}
		spec["cinderAPI"] = apiSpec

		raw := map[string]any{
			"apiVersion": "cinder.openstack.org/v1beta1",
			"kind":       "Cinder",
			"metadata": map[string]any{
				"name":      cinderTest.Instance.Name,
				"namespace": cinderTest.Instance.Namespace,
			},
			"spec": spec,
		}

		unstructuredObj := &unstructured.Unstructured{Object: raw}
		_, err := controllerutil.CreateOrPatch(
			th.Ctx, th.K8sClient, unstructuredObj, func() error { return nil })
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(
			ContainSubstring(
				"invalid: spec.cinderAPI.override.service[wrooong]: " +
					"Invalid value: \"wrooong\": invalid endpoint type: wrooong"),
		)
	})

	It("webhooks reject the request - cinderVolume key too long", func() {
		spec := GetDefaultCinderSpec()
		raw := map[string]any{
			"apiVersion": "cinder.openstack.org/v1beta1",
			"kind":       "Cinder",
			"metadata": map[string]any{
				"name":      cinderTest.Instance.Name,
				"namespace": cinderTest.Instance.Namespace,
			},
			"spec": spec,
		}

		volumeList := map[string]any{
			"foo-1234567890-1234567890-1234567890-1234567890-1234567890": GetDefaultCinderVolumeSpec(),
		}
		spec["cinderVolumes"] = volumeList

		unstructuredObj := &unstructured.Unstructured{Object: raw}
		_, err := controllerutil.CreateOrPatch(
			ctx, k8sClient, unstructuredObj, func() error { return nil })

		Expect(err).Should(HaveOccurred())
		var statusError *k8s_errors.StatusError
		Expect(errors.As(err, &statusError)).To(BeTrue())
		Expect(statusError.ErrStatus.Message).To(
			ContainSubstring(
				"Invalid value: \"foo-1234567890-1234567890-1234567890-1234567890-1234567890\": must be no more than 32 characters"),
		)
	})

	It("webhooks reject the request - cinderVolume wrong key/name", func() {
		spec := GetDefaultCinderSpec()
		raw := map[string]any{
			"apiVersion": "cinder.openstack.org/v1beta1",
			"kind":       "Cinder",
			"metadata": map[string]any{
				"name":      cinderTest.Instance.Name,
				"namespace": cinderTest.Instance.Namespace,
			},
			"spec": spec,
		}

		volumeList := map[string]any{
			"foo_bar": GetDefaultCinderVolumeSpec(),
		}
		spec["cinderVolumes"] = volumeList

		unstructuredObj := &unstructured.Unstructured{Object: raw}
		_, err := controllerutil.CreateOrPatch(
			ctx, k8sClient, unstructuredObj, func() error { return nil })

		Expect(err).Should(HaveOccurred())
		var statusError *k8s_errors.StatusError
		Expect(errors.As(err, &statusError)).To(BeTrue())
		Expect(statusError.ErrStatus.Message).To(
			ContainSubstring(
				"Invalid value: \"foo_bar\": a lowercase RFC 1123 label must consist of lower case alphanumeric characters"),
		)
	})

	DescribeTable("rejects wrong topology for",
		func(serviceNameFunc func() (string, string)) {

			component, errorPath := serviceNameFunc()
			expectedErrorMessage := fmt.Sprintf("spec.%s.namespace: Invalid value: \"namespace\": Customizing namespace field is not supported", errorPath)

			spec := GetDefaultCinderSpec()
			// API and Scheduler
			if component != "top-level" && component != "volume0" {
				spec[component] = map[string]any{
					"topologyRef": map[string]any{
						"name":      "bar",
						"namespace": "foo",
					},
				}
			}
			// cinderVolumes volume0
			if component == "volume0" {
				volumeList := map[string]any{
					"volume0": map[string]any{
						"topologyRef": map[string]any{
							"name":      "foo",
							"namespace": "bar",
						},
					},
				}
				spec["cinderVolumes"] = volumeList
				// top-level topologyRef
			} else {
				spec["topologyRef"] = map[string]any{
					"name":      "bar",
					"namespace": "foo",
				}
			}
			// Build the cinder CR
			raw := map[string]any{
				"apiVersion": "cinder.openstack.org/v1beta1",
				"kind":       "Cinder",
				"metadata": map[string]any{
					"name":      cinderTest.Instance.Name,
					"namespace": cinderTest.Instance.Namespace,
				},
				"spec": spec,
			}
			unstructuredObj := &unstructured.Unstructured{Object: raw}
			_, err := controllerutil.CreateOrPatch(
				th.Ctx, th.K8sClient, unstructuredObj, func() error { return nil })
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(
				ContainSubstring(expectedErrorMessage))
		},
		Entry("top-level topologyRef", func() (string, string) {
			return "top-level", "topologyRef"
		}),
		Entry("cinderAPI topologyRef", func() (string, string) {
			component := "cinderAPI"
			return component, fmt.Sprintf("%s.topologyRef", component)
		}),
		Entry("cinderScheduler topologyRef", func() (string, string) {
			component := "cinderScheduler"
			return component, fmt.Sprintf("%s.topologyRef", component)
		}),
		Entry("cinderVolume volume0 topologyRef", func() (string, string) {
			instance := "volume0"
			return instance, fmt.Sprintf("cinderVolumes[%s].topologyRef", instance)
		}),
	)

	It("webhooks reject the request - both cinderBackup interfaces are populated", func() {
		spec := GetDefaultCinderSpec()
		raw := map[string]any{
			"apiVersion": "cinder.openstack.org/v1beta1",
			"kind":       "Cinder",
			"metadata": map[string]any{
				"name":      cinderTest.Instance.Name,
				"namespace": cinderTest.Instance.Namespace,
			},
			"spec": spec,
		}
		cinderBackupList := map[string]any{
			"foo": map[string]any{
				"replicas": 1,
			},
		}
		cinderBackupDeprecated := map[string]any{
			"replicas": 1,
		}
		spec["cinderBackups"] = cinderBackupList
		spec["cinderBackup"] = cinderBackupDeprecated

		unstructuredObj := &unstructured.Unstructured{Object: raw}
		_, err := controllerutil.CreateOrPatch(
			ctx, k8sClient, unstructuredObj, func() error { return nil })

		Expect(err).Should(HaveOccurred())
		var statusError *k8s_errors.StatusError
		Expect(errors.As(err, &statusError)).To(BeTrue())
		Expect(statusError.ErrStatus.Message).To(
			ContainSubstring(
				"Usage of the deprecated 'cinderBackup' is forbidden when 'cinderBackups' is defined."),
		)
	})

	It("webhooks still allow to deploy cinderBackup using the old interface", func() {
		spec := GetDefaultCinderSpec()
		raw := map[string]any{
			"apiVersion": "cinder.openstack.org/v1beta1",
			"kind":       "Cinder",
			"metadata": map[string]any{
				"name":      cinderTest.Instance.Name,
				"namespace": cinderTest.Instance.Namespace,
			},
			"spec": spec,
		}
		cinderBackupDeprecated := map[string]any{
			"replicas": 1,
		}
		spec["cinderBackup"] = cinderBackupDeprecated

		unstructuredObj := &unstructured.Unstructured{Object: raw}
		_, err := controllerutil.CreateOrPatch(
			ctx, k8sClient, unstructuredObj, func() error { return nil })

		Expect(err).ShouldNot(HaveOccurred())
		var statusError *k8s_errors.StatusError
		Expect(errors.As(err, &statusError)).To(BeFalse())
	})

	When("An ApplicationCredential is created for Cinder", func() {
		var (
			acName       string
			acSecretName string
		)
		BeforeEach(func() {
			DeferCleanup(k8sClient.Delete, ctx,
				CreateCinderMessageBusSecret(
					cinderTest.Instance.Namespace,
					cinderTest.RabbitmqSecretName,
				),
			)
			DeferCleanup(k8sClient.Delete, ctx,
				CreateCinderSecret(
					cinderTest.Instance.Namespace, ACTestServicePasswordSecret))

			acName = fmt.Sprintf("ac-%s", cinder.ServiceName)
			acSecretName = acName + "-secret"

			// Create AC secret using helper
			DeferCleanup(k8sClient.Delete, ctx, CreateACSecret(cinderTest.Instance.Namespace, acSecretName))

			// Create Cinder with AC using helper
			spec := GetCinderSpecWithAC(acSecretName)
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}}}))
			DeferCleanup(keystone.DeleteKeystoneAPI,
				keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace),
			)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(cinderTest.Instance.Namespace, MemcachedInstance, memcachedv1.MemcachedSpec{}))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)

			// Create MariaDB account and database
			acc, accSecret := mariadb.CreateMariaDBAccountAndSecret(cinderTest.Database, mariadbv1.MariaDBAccountSpec{})
			DeferCleanup(k8sClient.Delete, ctx, acc)
			DeferCleanup(k8sClient.Delete, ctx, accSecret)
			mariadb.CreateMariaDBDatabase(cinderTest.Database.Namespace, cinderTest.Database.Name, mariadbv1.MariaDBDatabaseSpec{})
			DeferCleanup(k8sClient.Delete, ctx, mariadb.GetMariaDBDatabase(cinderTest.Database))

			// Create AC using helper
			ac := GetDefaultCinderAC(cinderTest.Instance.Namespace, acName)
			DeferCleanup(k8sClient.Delete, ctx, ac)
			Expect(k8sClient.Create(ctx, ac)).To(Succeed())

			fetched := GetKeystoneAC(types.NamespacedName{Namespace: ac.Namespace, Name: ac.Name})

			fetched.Status.SecretName = acSecretName
			now := metav1.Now()
			readyCond := condition.Condition{
				Type:               condition.ReadyCondition,
				Status:             corev1.ConditionTrue,
				Reason:             condition.ReadyReason,
				Message:            condition.ReadyMessage,
				LastTransitionTime: now,
			}
			fetched.Status.Conditions = condition.Conditions{readyCond}
			Expect(k8sClient.Status().Update(ctx, fetched)).To(Succeed())

			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)

			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)

			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})

		It("should render ApplicationCredential auth in CinderAPI config", func() {
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			// Verify Cinder has AC configured at top level
			Eventually(func(g Gomega) {
				cinderInstance := GetCinder(cinderTest.Instance)
				g.Expect(cinderInstance).NotTo(BeNil())
				g.Expect(cinderInstance.Spec.Auth.ApplicationCredentialSecret).To(Equal(acSecretName))
			}, timeout, interval).Should(Succeed())

			// Check Cinder config secret for AC auth
			Eventually(func(g Gomega) {
				configSecretName := types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      cinderTest.Instance.Name + "-config-data",
				}
				cfgSecret := th.GetSecret(configSecretName)
				g.Expect(cfgSecret).NotTo(BeNil())

				conf := string(cfgSecret.Data["00-global-defaults.conf"])

				// AC auth is configured
				g.Expect(conf).To(ContainSubstring("auth_type = v3applicationcredential"))
				g.Expect(conf).To(ContainSubstring("application_credential_id = test-ac-id"))
				g.Expect(conf).To(ContainSubstring("application_credential_secret = test-ac-secret"))

				// Password auth fields should not be present
				g.Expect(conf).NotTo(ContainSubstring("auth_type = password"))
				g.Expect(conf).NotTo(ContainSubstring("username = cinder"))
			}, timeout, interval).Should(Succeed())
		})

		It("should update config when AC secret is updated", func() {
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			// Wait for initial AC config
			Eventually(func(g Gomega) {
				configSecretName := types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      cinderTest.Instance.Name + "-config-data",
				}
				cfgSecret := th.GetSecret(configSecretName)
				g.Expect(cfgSecret).NotTo(BeNil())
				conf := string(cfgSecret.Data["00-global-defaults.conf"])
				g.Expect(conf).To(ContainSubstring("application_credential_id = test-ac-id"))
			}, timeout, interval).Should(Succeed())

			// Update the AC secret with new values
			secret := th.GetSecret(types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      acSecretName,
			})
			secret.Data[keystonev1.ACIDSecretKey] = []byte("updated-ac-id")
			secret.Data[keystonev1.ACSecretSecretKey] = []byte("updated-ac-secret")
			Expect(k8sClient.Update(ctx, &secret)).Should(Succeed())

			// Verify config is updated with new values
			Eventually(func(g Gomega) {
				configSecretName := types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      cinderTest.Instance.Name + "-config-data",
				}
				cfgSecret := th.GetSecret(configSecretName)
				g.Expect(cfgSecret).NotTo(BeNil())
				conf := string(cfgSecret.Data["00-global-defaults.conf"])
				g.Expect(conf).To(ContainSubstring("application_credential_id = updated-ac-id"))
				g.Expect(conf).To(ContainSubstring("application_credential_secret = updated-ac-secret"))
			}, timeout, interval).Should(Succeed())
		})

		It("should fallback to password auth when AC is removed", func() {
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)

			// Wait for initial AC config
			Eventually(func(g Gomega) {
				configSecretName := types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      cinderTest.Instance.Name + "-config-data",
				}
				cfgSecret := th.GetSecret(configSecretName)
				g.Expect(cfgSecret).NotTo(BeNil())
				conf := string(cfgSecret.Data["00-global-defaults.conf"])
				g.Expect(conf).To(ContainSubstring("auth_type = v3applicationcredential"))
			}, timeout, interval).Should(Succeed())

			// Remove AC secret reference from Cinder CR
			Eventually(func(g Gomega) {
				cinderInstance := GetCinder(cinderTest.Instance)
				cinderInstance.Spec.Auth.ApplicationCredentialSecret = ""
				g.Expect(k8sClient.Update(ctx, cinderInstance)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			// Verify config falls back to password auth
			Eventually(func(g Gomega) {
				configSecretName := types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      cinderTest.Instance.Name + "-config-data",
				}
				cfgSecret := th.GetSecret(configSecretName)
				g.Expect(cfgSecret).NotTo(BeNil())
				conf := string(cfgSecret.Data["00-global-defaults.conf"])
				g.Expect(conf).To(ContainSubstring("auth_type = password"))
				g.Expect(conf).NotTo(ContainSubstring("auth_type = v3applicationcredential"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder CR instance is built with custom probes", func() {
		stsOverride := GetProbeConfOverrides()
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()

			spec["cinderAPI"] = map[string]any{
				"override": map[string]any{
					"probes": map[string]any{
						"livenessProbes":  stsOverride,
						"readinessProbes": stsOverride,
					},
				},
			}
			spec["cinderScheduler"] = map[string]any{
				"override": map[string]any{
					"probes": map[string]any{
						"livenessProbes": stsOverride,
						// StartupProbes are set to the default values as no
						// overrides are provided
					},
				},
			}
			spec["cinderVolumes"] = map[string]any{
				"volume1": map[string]any{
					"override": map[string]any{
						"probes": map[string]any{
							"livenessProbes": stsOverride,
							// StartupProbes are set to the default values as no
							// overrides are provided
						},
					},
				},
			}
			spec["cinderBackup"] = map[string]any{
				"override": map[string]any{
					"probes": map[string]any{
						"livenessProbes": stsOverride,
					},
				},
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderName).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedv1.MemcachedSpec{}))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
		})
		It("Check the resulting commands and probes generated in the statefulSet", func() {
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
			// Check CinderAPI
			Eventually(func(g Gomega) {
				apiContainer := th.GetStatefulSet(cinderTest.CinderAPI).Spec.Template.Spec.Containers[1]
				g.Expect(apiContainer.Command).To(Equal([]string{"/usr/bin/dumb-init"}))
				g.Expect(apiContainer.Args).To(Equal([]string{"--single-child", "--", "/bin/bash", "-c", "/usr/sbin/httpd -DFOREGROUND"}))
				g.Expect(apiContainer.LivenessProbe).ToNot(BeNil())
				g.Expect(apiContainer.LivenessProbe.HTTPGet.Path).To(Equal(stsOverride["path"]))
				g.Expect(apiContainer.LivenessProbe.InitialDelaySeconds).To(Equal(stsOverride["initialDelaySeconds"]))
				g.Expect(apiContainer.LivenessProbe.TimeoutSeconds).To(Equal(stsOverride["timeoutSeconds"]))
				g.Expect(apiContainer.LivenessProbe.PeriodSeconds).To(Equal(stsOverride["periodSeconds"]))
				g.Expect(apiContainer.StartupProbe).To(BeNil())
				g.Expect(apiContainer.LivenessProbe).ToNot(BeNil())
				g.Expect(apiContainer.ReadinessProbe.InitialDelaySeconds).To(Equal(stsOverride["initialDelaySeconds"]))
				g.Expect(apiContainer.ReadinessProbe.TimeoutSeconds).To(Equal(stsOverride["timeoutSeconds"]))
				g.Expect(apiContainer.ReadinessProbe.PeriodSeconds).To(Equal(stsOverride["periodSeconds"]))
			}, timeout, interval).Should(Succeed())
			// Check CinderScheduler
			Eventually(func(g Gomega) {
				schedContainer := th.GetStatefulSet(cinderTest.CinderScheduler).Spec.Template.Spec.Containers[0]
				g.Expect(schedContainer.Command).To(Equal([]string{"/usr/bin/dumb-init"}))
				g.Expect(schedContainer.Args).To(Equal([]string{"--single-child", "--", "/bin/bash", "-c", "/usr/bin/cinder-scheduler --config-dir /etc/cinder/cinder.conf.d"}))
				g.Expect(schedContainer.LivenessProbe).ToNot(BeNil())
				g.Expect(schedContainer.LivenessProbe.HTTPGet.Path).To(Equal("/healthcheck"))
				g.Expect(schedContainer.LivenessProbe.InitialDelaySeconds).To(Equal(int32(20)))
				g.Expect(schedContainer.LivenessProbe.TimeoutSeconds).To(Equal(int32(30)))
				g.Expect(schedContainer.LivenessProbe.PeriodSeconds).To(Equal(int32(10)))
				g.Expect(schedContainer.ReadinessProbe).To(BeNil())
				// We do not override StartupProbes and we apply the defaults defined in the cinder-operator
				g.Expect(schedContainer.StartupProbe.InitialDelaySeconds).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.InitialDelaySeconds)))
				g.Expect(schedContainer.StartupProbe.TimeoutSeconds).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.TimeoutSeconds)))
				g.Expect(schedContainer.StartupProbe.PeriodSeconds).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.PeriodSeconds)))
				g.Expect(schedContainer.StartupProbe.FailureThreshold).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.FailureThreshold)))
			}, timeout, interval).Should(Succeed())
			// Check CinderVolume
			Eventually(func(g Gomega) {
				volContainer := th.GetStatefulSet(cinderTest.CinderVolumes[0]).Spec.Template.Spec.Containers[0]
				g.Expect(volContainer.Command).To(Equal([]string{"/usr/bin/dumb-init"}))
				g.Expect(volContainer.Args).To(Equal([]string{"--single-child", "--", "/bin/bash", "-c", "/usr/bin/cinder-volume --config-dir /etc/cinder/cinder.conf.d"}))
				g.Expect(volContainer.LivenessProbe).ToNot(BeNil())
				g.Expect(volContainer.LivenessProbe.HTTPGet.Path).To(Equal("/healthcheck"))
				g.Expect(volContainer.LivenessProbe.InitialDelaySeconds).To(Equal(int32(20)))
				g.Expect(volContainer.LivenessProbe.TimeoutSeconds).To(Equal(int32(30)))
				g.Expect(volContainer.LivenessProbe.PeriodSeconds).To(Equal(int32(10)))
				g.Expect(volContainer.ReadinessProbe).To(BeNil())
				// We do not override StartupProbes and we apply the defaults defined in the cinder-operator
				g.Expect(volContainer.StartupProbe.InitialDelaySeconds).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.InitialDelaySeconds)))
				g.Expect(volContainer.StartupProbe.TimeoutSeconds).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.TimeoutSeconds)))
				g.Expect(volContainer.StartupProbe.PeriodSeconds).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.PeriodSeconds)))
				g.Expect(volContainer.StartupProbe.FailureThreshold).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.FailureThreshold)))
			}, timeout, interval).Should(Succeed())
			// Check CinderBackup
			Eventually(func(g Gomega) {
				bkpContainer := th.GetStatefulSet(cinderTest.CinderBackup).Spec.Template.Spec.Containers[0]
				g.Expect(bkpContainer.Command).To(Equal([]string{"/usr/bin/dumb-init"}))
				g.Expect(bkpContainer.Args).To(Equal([]string{"--single-child", "--", "/bin/bash", "-c", "/usr/bin/cinder-backup --config-dir /etc/cinder/cinder.conf.d"}))
				g.Expect(bkpContainer.LivenessProbe).ToNot(BeNil())
				g.Expect(bkpContainer.LivenessProbe.HTTPGet.Path).To(Equal("/healthcheck"))
				g.Expect(bkpContainer.LivenessProbe.InitialDelaySeconds).To(Equal(int32(20)))
				g.Expect(bkpContainer.LivenessProbe.TimeoutSeconds).To(Equal(int32(30)))
				g.Expect(bkpContainer.LivenessProbe.PeriodSeconds).To(Equal(int32(10)))
				g.Expect(bkpContainer.ReadinessProbe).To(BeNil())
				// We do not override StartupProbes and we apply the defaults defined in the cinder-operator
				g.Expect(bkpContainer.StartupProbe.InitialDelaySeconds).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.InitialDelaySeconds)))
				g.Expect(bkpContainer.StartupProbe.TimeoutSeconds).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.TimeoutSeconds)))
				g.Expect(bkpContainer.StartupProbe.PeriodSeconds).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.PeriodSeconds)))
				g.Expect(bkpContainer.StartupProbe.FailureThreshold).To(Equal(int32(cinder.GetDefaultProbesRPCWorker(60).StartupProbes.FailureThreshold)))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("ApplicationCredential consumer finalizer is managed", func() {
		var (
			acSecretName          string
			servicePasswordSecret string
		)

		BeforeEach(func() {
			servicePasswordSecret = ACTestServicePasswordSecret

			DeferCleanup(k8sClient.Delete, ctx,
				CreateCinderMessageBusSecret(
					cinderTest.Instance.Namespace,
					cinderTest.RabbitmqSecretName,
				),
			)
			DeferCleanup(k8sClient.Delete, ctx,
				CreateCinderSecret(cinderTest.Instance.Namespace, servicePasswordSecret))

			acSecretName = "ac-cinder-a1b2c-secret" //nolint:gosec // G101
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: cinderTest.Instance.Namespace,
					Name:      acSecretName,
				},
				Data: map[string][]byte{
					keystonev1.ACIDSecretKey:     []byte("a1b2ctest-ac-id"),
					keystonev1.ACSecretSecretKey: []byte("test-ac-secret"),
				},
			}
			DeferCleanup(k8sClient.Delete, ctx, secret)
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())

			spec := GetCinderSpecWithAC(acSecretName)
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}}}))

			acc, accSecret := mariadb.CreateMariaDBAccountAndSecret(cinderTest.Database, mariadbv1.MariaDBAccountSpec{})
			DeferCleanup(k8sClient.Delete, ctx, acc)
			DeferCleanup(k8sClient.Delete, ctx, accSecret)
			mariadb.CreateMariaDBDatabase(cinderTest.Database.Namespace, cinderTest.Database.Name, mariadbv1.MariaDBDatabaseSpec{})
			DeferCleanup(k8sClient.Delete, ctx, mariadb.GetMariaDBDatabase(cinderTest.Database))

			DeferCleanup(keystone.DeleteKeystoneAPI,
				keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))

			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(cinderTest.Instance.Namespace, MemcachedInstance, memcachedv1.MemcachedSpec{}))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)

			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})

		It("should add the consumer finalizer to the AC secret", func() {
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      acSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.ACConsumerFinalizer))
			}, timeout, interval).Should(Succeed())
		})

		It("should track the consumed AC secret in status", func() {
			Eventually(func(g Gomega) {
				c := GetCinder(cinderTest.Instance)
				g.Expect(c.Status.ApplicationCredentialSecret).To(Equal(acSecretName))
			}, timeout, interval).Should(Succeed())
		})

		It("should move the finalizer from the old to the new secret on rotation", func() {
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      acSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.ACConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
			Eventually(func(g Gomega) {
				c := GetCinder(cinderTest.Instance)
				g.Expect(c.Status.Conditions.IsTrue(condition.ReadyCondition)).To(BeTrue())
			}, timeout, interval).Should(Succeed())

			newACSecretName := "ac-cinder-x9y8z-secret" //nolint:gosec // G101
			newSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: cinderTest.Instance.Namespace,
					Name:      newACSecretName,
				},
				Data: map[string][]byte{
					keystonev1.ACIDSecretKey:     []byte("x9y8zrotated-ac-id"),
					keystonev1.ACSecretSecretKey: []byte("rotated-ac-secret"),
				},
			}
			DeferCleanup(k8sClient.Delete, ctx, newSecret)
			Expect(k8sClient.Create(ctx, newSecret)).To(Succeed())

			Eventually(func(g Gomega) {
				c := GetCinder(cinderTest.Instance)
				c.Spec.Auth.ApplicationCredentialSecret = newACSecretName
				g.Expect(k8sClient.Update(ctx, c)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      newACSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.ACConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      acSecretName,
				})
				g.Expect(secret.Finalizers).NotTo(
					ContainElement(cinder.ACConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				c := GetCinder(cinderTest.Instance)
				g.Expect(c.Status.ApplicationCredentialSecret).To(Equal(newACSecretName))
			}, timeout, interval).Should(Succeed())
		})

		It("should remove finalizer and clear status when AC secret is removed from spec", func() {
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
			Eventually(func(g Gomega) {
				c := GetCinder(cinderTest.Instance)
				g.Expect(c.Status.Conditions.IsTrue(condition.ReadyCondition)).To(BeTrue())
				g.Expect(c.Status.ApplicationCredentialSecret).To(Equal(acSecretName))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				c := GetCinder(cinderTest.Instance)
				c.Spec.Auth.ApplicationCredentialSecret = ""
				g.Expect(k8sClient.Update(ctx, c)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      acSecretName,
				})
				g.Expect(secret.Finalizers).NotTo(
					ContainElement(cinder.ACConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				c := GetCinder(cinderTest.Instance)
				g.Expect(c.Status.ApplicationCredentialSecret).To(Equal(""))
			}, timeout, interval).Should(Succeed())
		})

		It("should remove the consumer finalizer from AC secret on CR deletion", func() {
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      acSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.ACConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			th.DeleteInstance(GetCinder(cinderTest.Instance))

			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      acSecretName,
				})
				g.Expect(secret.Finalizers).NotTo(
					ContainElement(cinder.ACConsumerFinalizer))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("TransportURL consumer finalizer is managed", func() {
		BeforeEach(func() {
			DeferCleanup(k8sClient.Delete, ctx,
				CreateCinderMessageBusSecret(
					cinderTest.Instance.Namespace,
					cinderTest.RabbitmqSecretName,
				),
			)
			spec := GetDefaultCinderSpec()
			delete(spec, "cinderVolume")
			spec["cinderVolumes"] = map[string]any{
				"volume1": map[string]any{},
			}
			backupSpec := GetDefaultCinderBackupSpec()
			backupSpec["replicas"] = 0
			spec["cinderBackup"] = backupSpec
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}}}))

			acc, accSecret := mariadb.CreateMariaDBAccountAndSecret(cinderTest.Database, mariadbv1.MariaDBAccountSpec{})
			DeferCleanup(k8sClient.Delete, ctx, acc)
			DeferCleanup(k8sClient.Delete, ctx, accSecret)
			mariadb.CreateMariaDBDatabase(cinderTest.Database.Namespace, cinderTest.Database.Name, mariadbv1.MariaDBDatabaseSpec{})
			DeferCleanup(k8sClient.Delete, ctx, mariadb.GetMariaDBDatabase(cinderTest.Database))

			DeferCleanup(keystone.DeleteKeystoneAPI,
				keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))

			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(cinderTest.Instance.Namespace, MemcachedInstance, memcachedv1.MemcachedSpec{}))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)

			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})

		It("should add the consumer finalizer to the transport secret", func() {
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      cinderTest.RabbitmqSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.TransportConsumerFinalizer))
			}, timeout, interval).Should(Succeed())
		})

		It("should remove the consumer finalizer from transport secret on CR deletion", func() {
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      cinderTest.RabbitmqSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.TransportConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			th.DeleteInstance(GetCinder(cinderTest.Instance))

			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      cinderTest.RabbitmqSecretName,
				})
				g.Expect(secret.Finalizers).NotTo(
					ContainElement(cinder.TransportConsumerFinalizer))
			}, timeout, interval).Should(Succeed())
		})

		It("should move the finalizer from the old to the new secret on transport rotation", func() {
			oldSecretName := cinderTest.RabbitmqSecretName
			newSecretName := "rabbitmq-secret-rotated"

			// Wait for the consumer finalizer to be added to the old secret
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      oldSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.TransportConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			// Get cinder to fully ready state (jobs already simulated in BeforeEach)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
			Eventually(func(g Gomega) {
				c := GetCinder(cinderTest.Instance)
				g.Expect(c.Status.Conditions.IsTrue(condition.ReadyCondition)).To(BeTrue())
				g.Expect(c.Status.TransportURLSecret).To(Equal(oldSecretName))
			}, timeout, interval).Should(Succeed())

			// Create the new rotated secret with DIFFERENT content
			newSecret := th.CreateSecret(
				types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      newSecretName,
				},
				map[string][]byte{
					"transport_url": []byte("rabbit://rotated-user:rotated-pass@rabbitmq/fake"),
				},
			)
			DeferCleanup(k8sClient.Delete, ctx, newSecret)

			// Simulate transport rotation: update TransportURL status with new secret name
			Eventually(func(g Gomega) {
				transport := infra.GetTransportURL(cinderTest.CinderTransportURL)
				transport.Status.SecretName = newSecretName
				g.Expect(k8sClient.Status().Update(ctx, transport)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			// Verify finalizer is added to the new secret
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      newSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.TransportConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			// The old secret's finalizer should NOT be removed yet — sub-CRs
			// are re-deploying with new credentials and are not ready
			Consistently(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      oldSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.TransportConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			// Simulate sub-CRs becoming ready with the new credentials by
			// directly updating their status. We bypass the sub-CR controllers
			// because envtest has no real StatefulSet controller, causing the
			// sub-CR controllers to enter exponential backoff.
			Eventually(func(g Gomega) {
				for _, name := range []types.NamespacedName{
					cinderTest.CinderAPI,
					cinderTest.CinderScheduler,
					cinderTest.CinderVolumes[0],
				} {
					th.SimulateStatefulSetReplicaReady(name)
				}
				// Also trigger a parent reconcile by touching the Cinder CR
				c := GetCinder(cinderTest.Instance)
				if c.Annotations == nil {
					c.Annotations = map[string]string{}
				}
				c.Annotations["test-reconcile-trigger"] = fmt.Sprintf("%d", time.Now().UnixNano())
				g.Expect(k8sClient.Update(ctx, c)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			// Verify old finalizer is removed and status updated
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      oldSecretName,
				})
				g.Expect(secret.Finalizers).NotTo(
					ContainElement(cinder.TransportConsumerFinalizer))
				c := GetCinder(cinderTest.Instance)
				g.Expect(c.Status.TransportURLSecret).To(Equal(newSecretName))
			}, 10*time.Second, interval).Should(Succeed())
		})

		It("should hold the finalizer until the last sub-CR is ready", func() {
			oldSecretName := cinderTest.RabbitmqSecretName
			newSecretName := "rabbitmq-secret-rotated"

			// Get cinder to fully ready state
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
			th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
			Eventually(func(g Gomega) {
				c := GetCinder(cinderTest.Instance)
				g.Expect(c.Status.Conditions.IsTrue(condition.ReadyCondition)).To(BeTrue())
			}, timeout, interval).Should(Succeed())

			// Create the new rotated secret
			newSecret := th.CreateSecret(
				types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      newSecretName,
				},
				map[string][]byte{
					"transport_url": []byte("rabbit://rotated-user:rotated-pass@rabbitmq/fake"),
				},
			)
			DeferCleanup(k8sClient.Delete, ctx, newSecret)

			// Trigger rotation
			Eventually(func(g Gomega) {
				transport := infra.GetTransportURL(cinderTest.CinderTransportURL)
				transport.Status.SecretName = newSecretName
				g.Expect(k8sClient.Status().Update(ctx, transport)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			// Wait for new secret to get the finalizer
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      newSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.TransportConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			// Simulate only CinderAPI and CinderScheduler ready, but NOT CinderVolume.
			// The finalizer on the old secret MUST be held.
			Eventually(func(g Gomega) {
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
				c := GetCinder(cinderTest.Instance)
				if c.Annotations == nil {
					c.Annotations = map[string]string{}
				}
				c.Annotations["test-reconcile-trigger"] = fmt.Sprintf("%d", time.Now().UnixNano())
				g.Expect(k8sClient.Update(ctx, c)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			// Verify old secret's finalizer is still held (CinderVolume not ready)
			Consistently(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      oldSecretName,
				})
				g.Expect(secret.Finalizers).To(
					ContainElement(cinder.TransportConsumerFinalizer))
			}, timeout, interval).Should(Succeed())

			// Now simulate all sub-CRs ready including CinderVolume
			Eventually(func(g Gomega) {
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
				c := GetCinder(cinderTest.Instance)
				if c.Annotations == nil {
					c.Annotations = map[string]string{}
				}
				c.Annotations["test-reconcile-trigger"] = fmt.Sprintf("%d", time.Now().UnixNano())
				g.Expect(k8sClient.Update(ctx, c)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			// Now the finalizer should be released
			Eventually(func(g Gomega) {
				secret := th.GetSecret(types.NamespacedName{
					Namespace: cinderTest.Instance.Namespace,
					Name:      oldSecretName,
				})
				g.Expect(secret.Finalizers).NotTo(
					ContainElement(cinder.TransportConsumerFinalizer))
			}, 10*time.Second, interval).Should(Succeed())
		})
	})
})

var _ = Describe("Cinder with RabbitMQ custom vhost and user", func() {
	var memcachedSpec memcachedv1.MemcachedSpec

	BeforeEach(func() {
		err := os.Setenv("OPERATOR_TEMPLATES", "../../templates")
		Expect(err).NotTo(HaveOccurred())

		memcachedSpec = memcachedv1.MemcachedSpec{
			MemcachedSpecCore: memcachedv1.MemcachedSpecCore{
				Replicas: ptr.To(int32(3)),
			},
		}
	})

	When("Cinder is created with custom RabbitMQ vhost and user", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["messagingBus"] = map[string]any{
				"user":  "custom-user",
				"vhost": "custom-vhost",
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should create TransportURL with custom vhost and user", func() {
			Eventually(func(g Gomega) {
				transportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(transportURL.Spec.Username).To(Equal("custom-user"))
				g.Expect(transportURL.Spec.Vhost).To(Equal("custom-vhost"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder is created with default RabbitMQ configuration", func() {
		BeforeEach(func() {
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, GetDefaultCinderSpec()))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should create TransportURL with default vhost and user", func() {
			Eventually(func(g Gomega) {
				transportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(transportURL.Spec.Username).To(Equal(""))
				g.Expect(transportURL.Spec.Vhost).To(Equal(""))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder is created with only custom RabbitMQ user", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["messagingBus"] = map[string]any{
				"user": "custom-user-only",
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should create TransportURL with custom user and default vhost", func() {
			Eventually(func(g Gomega) {
				transportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(transportURL.Spec.Username).To(Equal("custom-user-only"))
				g.Expect(transportURL.Spec.Vhost).To(Equal(""))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder is created with only custom RabbitMQ vhost", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["messagingBus"] = map[string]any{
				"vhost": "custom-vhost-only",
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should create TransportURL with custom vhost and default user", func() {
			Eventually(func(g Gomega) {
				transportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(transportURL.Spec.Username).To(Equal(""))
				g.Expect(transportURL.Spec.Vhost).To(Equal("custom-vhost-only"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder RabbitMQ configuration is updated", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["messagingBus"] = map[string]any{
				"user":  "initial-user",
				"vhost": "initial-vhost",
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should update TransportURL when RabbitMQ configuration changes", func() {
			// Verify initial configuration
			Eventually(func(g Gomega) {
				transportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(transportURL.Spec.Username).To(Equal("initial-user"))
				g.Expect(transportURL.Spec.Vhost).To(Equal("initial-vhost"))
			}, timeout, interval).Should(Succeed())

			// Update the Cinder CR with new RabbitMQ configuration
			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderTest.Instance)
				cinder.Spec.MessagingBus.User = "updated-user"
				cinder.Spec.MessagingBus.Vhost = "updated-vhost"
				g.Expect(k8sClient.Update(ctx, cinder)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			// Verify the TransportURL is updated
			Eventually(func(g Gomega) {
				transportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(transportURL.Spec.Username).To(Equal("updated-user"))
				g.Expect(transportURL.Spec.Vhost).To(Equal("updated-vhost"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder is created with different RabbitMQ configs for main and notifications", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["messagingBus"] = map[string]any{
				"user":  "main-user",
				"vhost": "main-vhost",
			}
			spec["notificationsBus"] = map[string]any{
				"cluster": "rabbitmq-notifications",
				"user":    "notifications-user",
				"vhost":   "notifications-vhost",
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, "rabbitmq-notifications-secret"))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			infra.SimulateTransportURLReady(types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      fmt.Sprintf("%s-cinder-notifications-transport", cinderTest.Instance.Name),
			})
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should use different credentials for main and notifications TransportURLs", func() {
			// Verify main TransportURL has main-specific config
			Eventually(func(g Gomega) {
				transportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(transportURL.Spec.Username).To(Equal("main-user"))
				g.Expect(transportURL.Spec.Vhost).To(Equal("main-vhost"))
				g.Expect(transportURL.Spec.RabbitmqClusterName).To(Equal(cinderTest.RabbitmqClusterName))
			}, timeout, interval).Should(Succeed())

			// Verify notifications TransportURL has notifications-specific config
			notificationsTransportURLName := types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      fmt.Sprintf("%s-cinder-notifications-transport", cinderTest.Instance.Name),
			}
			infra.SimulateTransportURLReady(notificationsTransportURLName)

			Eventually(func(g Gomega) {
				notificationsTransportURL := infra.GetTransportURL(notificationsTransportURLName)
				g.Expect(notificationsTransportURL.Spec.Username).To(Equal("notifications-user"))
				g.Expect(notificationsTransportURL.Spec.Vhost).To(Equal("notifications-vhost"))
				g.Expect(notificationsTransportURL.Spec.RabbitmqClusterName).To(Equal("rabbitmq-notifications"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder is created with notifications bus using default credentials", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["notificationsBus"] = map[string]any{
				"cluster": "rabbitmq-notifications",
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, "rabbitmq-notifications-secret"))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			infra.SimulateTransportURLReady(types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      fmt.Sprintf("%s-cinder-notifications-transport", cinderTest.Instance.Name),
			})
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should create both TransportURLs with default credentials", func() {
			// Verify main TransportURL has default config
			Eventually(func(g Gomega) {
				transportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(transportURL.Spec.Username).To(Equal(""))
				g.Expect(transportURL.Spec.Vhost).To(Equal(""))
			}, timeout, interval).Should(Succeed())

			// Verify notifications TransportURL also has default config
			notificationsTransportURLName := types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      fmt.Sprintf("%s-cinder-notifications-transport", cinderTest.Instance.Name),
			}
			infra.SimulateTransportURLReady(notificationsTransportURLName)

			Eventually(func(g Gomega) {
				notificationsTransportURL := infra.GetTransportURL(notificationsTransportURLName)
				g.Expect(notificationsTransportURL.Spec.Username).To(Equal(""))
				g.Expect(notificationsTransportURL.Spec.Vhost).To(Equal(""))
				g.Expect(notificationsTransportURL.Spec.RabbitmqClusterName).To(Equal("rabbitmq-notifications"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder is created with same RabbitMQ cluster but different vhost/user for notifications", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["messagingBus"] = map[string]any{
				"cluster": "rabbitmq",
				"user":    "main-user",
				"vhost":   "main-vhost",
			}
			spec["notificationsBus"] = map[string]any{
				"cluster": "rabbitmq", // Same cluster as messaging
				"user":    "notifications-user",
				"vhost":   "notifications-vhost",
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			infra.SimulateTransportURLReady(types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      fmt.Sprintf("%s-cinder-notifications-transport", cinderTest.Instance.Name),
			})
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
		})

		It("should create separate TransportURLs for main and notifications even with same cluster", func() {
			// Verify main TransportURL has main-specific config
			Eventually(func(g Gomega) {
				transportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				g.Expect(transportURL.Spec.Username).To(Equal("main-user"))
				g.Expect(transportURL.Spec.Vhost).To(Equal("main-vhost"))
				g.Expect(transportURL.Spec.RabbitmqClusterName).To(Equal(cinderTest.RabbitmqClusterName))
			}, timeout, interval).Should(Succeed())

			// Verify notifications TransportURL has notifications-specific config
			// Even though using same cluster, it should create a separate TransportURL CR
			notificationsTransportURLName := types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      fmt.Sprintf("%s-cinder-notifications-transport", cinderTest.Instance.Name),
			}
			infra.SimulateTransportURLReady(notificationsTransportURLName)

			Eventually(func(g Gomega) {
				notificationsTransportURL := infra.GetTransportURL(notificationsTransportURLName)
				g.Expect(notificationsTransportURL.Spec.Username).To(Equal("notifications-user"))
				g.Expect(notificationsTransportURL.Spec.Vhost).To(Equal("notifications-vhost"))
				g.Expect(notificationsTransportURL.Spec.RabbitmqClusterName).To(Equal("rabbitmq"))
			}, timeout, interval).Should(Succeed())

			// Verify that both TransportURLs exist and are different CRs
			Eventually(func(g Gomega) {
				mainTransportURL := infra.GetTransportURL(cinderTest.CinderTransportURL)
				notificationsTransportURL := infra.GetTransportURL(notificationsTransportURLName)

				// They should have the same cluster name
				g.Expect(mainTransportURL.Spec.RabbitmqClusterName).To(Equal(notificationsTransportURL.Spec.RabbitmqClusterName))

				// But different vhosts and users
				g.Expect(mainTransportURL.Spec.Vhost).ToNot(Equal(notificationsTransportURL.Spec.Vhost))
				g.Expect(mainTransportURL.Spec.Username).ToNot(Equal(notificationsTransportURL.Spec.Username))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("Cinder notifications are disabled after creation", func() {
		BeforeEach(func() {
			DeferCleanup(k8sClient.Delete, ctx,
				CreateCinderMessageBusSecret(
					cinderTest.Instance.Namespace,
					cinderTest.RabbitmqSecretName,
				),
			)
			DeferCleanup(k8sClient.Delete, ctx,
				CreateCinderMessageBusSecret(
					cinderTest.Instance.Namespace,
					"rabbitmq-notifications-secret",
				),
			)
			spec := GetDefaultCinderSpec()
			// Start with notifications enabled
			spec["notificationsBus"] = map[string]any{
				"cluster": "rabbitmq-notifications",
			}
			delete(spec, "cinderVolume")
			spec["cinderVolumes"] = map[string]any{
				"volume1": map[string]any{},
			}
			backupSpec := GetDefaultCinderBackupSpec()
			backupSpec["replicas"] = 0
			spec["cinderBackup"] = backupSpec
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderTest.Instance).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)

			acc, accSecret := mariadb.CreateMariaDBAccountAndSecret(cinderTest.Database, mariadbv1.MariaDBAccountSpec{})
			DeferCleanup(k8sClient.Delete, ctx, acc)
			DeferCleanup(k8sClient.Delete, ctx, accSecret)
			mariadb.CreateMariaDBDatabase(cinderTest.Database.Namespace, cinderTest.Database.Name, mariadbv1.MariaDBDatabaseSpec{})
			DeferCleanup(k8sClient.Delete, ctx, mariadb.GetMariaDBDatabase(cinderTest.Database))

			DeferCleanup(keystone.DeleteKeystoneAPI,
				keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))

			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)

			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			infra.SimulateTransportURLReady(types.NamespacedName{
				Namespace: cinderTest.Instance.Namespace,
				Name:      fmt.Sprintf("%s-cinder-notifications-transport", cinderTest.Instance.Name),
			})
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})

		It("should remove NotificationsURLSecret when notificationsBus is set to empty", func() {
			// Verify notifications are enabled
			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderTest.Instance)
				g.Expect(cinder.Status.NotificationsURLSecret).ToNot(BeNil())
				g.Expect(*cinder.Status.NotificationsURLSecret).ToNot(Equal(""))
			}, timeout, interval).Should(Succeed())

			// Now disable notifications by clearing both the deprecated field and the new field
			Eventually(func(g Gomega) {
				cinder := GetCinder(cinderTest.Instance)
				cinder.Spec.NotificationsBusInstance = nil
				cinder.Spec.NotificationsBus = nil
				g.Expect(k8sClient.Update(ctx, cinder)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			// Teardown of the notifications transport URL secret's consumer
			// finalizer is deferred until the workload has rolled out a config
			// that no longer references it (allServicesReady). Removing the
			// notifications bus changes the config input hash and rolls the
			// StatefulSets, so keep the whole readiness chain green (endpoint +
			// StatefulSets, re-marked for the new generation each iteration)
			// until the guarded teardown fires and the secret is cleared.
			Eventually(func(g Gomega) {
				keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderAPI)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderScheduler)
				th.SimulateStatefulSetReplicaReady(cinderTest.CinderVolumes[0])
				cinder := GetCinder(cinderTest.Instance)
				g.Expect(cinder.Status.NotificationsURLSecret).To(BeNil())
				g.Expect(cinder.Status.TransportURLSecret).ToNot(Equal(""))
			}, timeout*5, interval).Should(Succeed())
		})
	})
})

var _ = Describe("Cinder config secret recreation", func() {
	var memcachedSpec memcachedv1.MemcachedSpec

	BeforeEach(func() {
		err := os.Setenv("OPERATOR_TEMPLATES", "../../templates")
		Expect(err).NotTo(HaveOccurred())

		memcachedSpec = memcachedv1.MemcachedSpec{
			MemcachedSpecCore: memcachedv1.MemcachedSpecCore{
				Replicas: ptr.To(int32(3)),
			},
		}
	})

	When("Cinder is fully deployed and an owned config secret is deleted", func() {
		BeforeEach(func() {
			spec := GetDefaultCinderSpec()
			spec["cinderVolumes"] = map[string]any{
				"volume1": map[string]any{
					"containerImage": cinderTest.ContainerImage,
				},
			}
			DeferCleanup(th.DeleteInstance, CreateCinder(cinderTest.Instance, spec))
			DeferCleanup(k8sClient.Delete, ctx, CreateCinderMessageBusSecret(cinderTest.Instance.Namespace, cinderTest.RabbitmqSecretName))
			DeferCleanup(
				mariadb.DeleteDBService,
				mariadb.CreateDBService(
					cinderTest.Instance.Namespace,
					GetCinder(cinderName).Spec.DatabaseInstance,
					corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 3306}},
					},
				),
			)
			infra.SimulateTransportURLReady(cinderTest.CinderTransportURL)
			DeferCleanup(infra.DeleteMemcached, infra.CreateMemcached(namespace, cinderTest.MemcachedInstance, memcachedSpec))
			infra.SimulateMemcachedReady(cinderTest.CinderMemcached)
			DeferCleanup(keystone.DeleteKeystoneAPI, keystone.CreateKeystoneAPI(cinderTest.Instance.Namespace))
			mariadb.SimulateMariaDBAccountCompleted(cinderTest.Database)
			mariadb.SimulateMariaDBDatabaseCompleted(cinderTest.Database)
			th.SimulateJobSuccess(cinderTest.CinderDBSync)
			th.SimulateJobSuccess(cinderTest.CinderOnlineDataMigration)
			keystone.SimulateKeystoneServiceReady(cinderTest.CinderKeystoneService)
			keystone.SimulateKeystoneEndpointReady(cinderTest.CinderKeystoneEndpoint)
		})

		It("recreates the CinderAPI config-data secret after deletion", func() {
			apiConfigSecret := types.NamespacedName{
				Namespace: cinderTest.CinderAPI.Namespace,
				Name:      fmt.Sprintf("%s-config-data", cinderTest.CinderAPI.Name),
			}

			// Wait for the CinderAPI config-data secret to be created
			configSecret := th.GetSecret(apiConfigSecret)
			Expect(configSecret.Data).NotTo(BeEmpty())

			// Delete the owned config-data secret
			th.DeleteSecret(apiConfigSecret)

			// The Owns(&corev1.Secret{}) watch should trigger reconciliation
			// and recreate the secret
			recreatedSecret := th.GetSecret(apiConfigSecret)
			Expect(recreatedSecret.Data).NotTo(BeEmpty())
		})

		It("recreates the CinderScheduler config-data secret after deletion", func() {
			schedulerConfigSecret := types.NamespacedName{
				Namespace: cinderTest.CinderScheduler.Namespace,
				Name:      fmt.Sprintf("%s-config-data", cinderTest.CinderScheduler.Name),
			}

			// Wait for the CinderScheduler config-data secret to be created
			configSecret := th.GetSecret(schedulerConfigSecret)
			Expect(configSecret.Data).NotTo(BeEmpty())

			// Delete the owned config-data secret
			th.DeleteSecret(schedulerConfigSecret)

			// The Owns(&corev1.Secret{}) watch should trigger reconciliation
			// and recreate the secret
			recreatedSecret := th.GetSecret(schedulerConfigSecret)
			Expect(recreatedSecret.Data).NotTo(BeEmpty())
		})

		It("recreates the CinderVolume config-data secret after deletion", func() {
			volumeConfigSecret := types.NamespacedName{
				Namespace: cinderTest.CinderVolumes[0].Namespace,
				Name:      fmt.Sprintf("%s-config-data", cinderTest.CinderVolumes[0].Name),
			}

			// Wait for the CinderVolume config-data secret to be created
			configSecret := th.GetSecret(volumeConfigSecret)
			Expect(configSecret.Data).NotTo(BeEmpty())

			// Delete the owned config-data secret
			th.DeleteSecret(volumeConfigSecret)

			// The Owns(&corev1.Secret{}) watch should trigger reconciliation
			// and recreate the secret
			recreatedSecret := th.GetSecret(volumeConfigSecret)
			Expect(recreatedSecret.Data).NotTo(BeEmpty())
		})
	})
})
